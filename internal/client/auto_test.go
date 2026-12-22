package client

import (
	"context"
	"io"
	"math/rand/v2"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"xu/internal/config"
	"xu/internal/proto"
	"xu/internal/server"
	"xu/internal/socks5"
	"xu/internal/transport"
)

func TestLossWindowHysteresis(t *testing.T) {
	start := time.Now()
	w := lossWindow{lastSwitch: start.Add(-autoHoldFor)}
	peer := proto.Metrics{Packets: 1000, Lost: 40, RTTMillis: 120}
	for i := 0; i < 4; i++ {
		want, ok := w.next(start.Add(time.Duration(i)*autoSampleEvery), 1000, 20, 120*time.Millisecond, peer, false)
		if ok || want {
			t.Fatalf("sample %d switched before sustained threshold", i)
		}
	}
	want, ok := w.next(start.Add(4*autoSampleEvery), 1000, 20, 120*time.Millisecond, peer, false)
	if !ok || !want {
		t.Fatal("2% sustained loss did not request FEC")
	}
	// 切换保持期内即使恢复也不立即降回。
	w.lastSwitch = start.Add(4 * autoSampleEvery)
	clean := proto.Metrics{Packets: 1000, Lost: 0, RTTMillis: 120}
	for i := 5; i < 64; i++ {
		want, ok = w.next(start.Add(time.Duration(i)*autoSampleEvery), 1000, 0, 120*time.Millisecond, clean, true)
		if ok || !want {
			t.Fatalf("sample %d violated hold/hysteresis", i)
		}
	}
	// 保持期结束后还需完整连续低丢包窗口。
	for i := 65; i < 94; i++ {
		w.next(start.Add(time.Duration(i)*autoSampleEvery), 1000, 0, 120*time.Millisecond, clean, true)
	}
	want, ok = w.next(start.Add(94*autoSampleEvery), 1000, 0, 120*time.Millisecond, clean, true)
	if !ok || want {
		t.Fatal("sustained clean path did not request QUIC")
	}
}

type autoRelay struct {
	front, back *net.UDPConn
	server      net.Addr
	client      atomic.Value
	loss        atomic.Uint64
}

func newAutoRelay(t *testing.T, server net.Addr) *autoRelay {
	r := &autoRelay{server: server}
	var err error
	r.front, err = net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	r.back, err = net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	go r.pipe(r.front, true)
	go r.pipe(r.back, false)
	t.Cleanup(func() { r.front.Close(); r.back.Close() })
	return r
}

func (r *autoRelay) pipe(src *net.UDPConn, up bool) {
	buf := make([]byte, 65536)
	for {
		n, a, err := src.ReadFromUDP(buf)
		if err != nil {
			return
		}
		if up {
			r.client.Store(a)
		}
		loss := float64(r.loss.Load()) / 1000
		if rand.Float64() < loss {
			continue
		}
		b := append([]byte(nil), buf[:n]...)
		if up {
			r.back.WriteTo(b, r.server)
		} else if a := r.client.Load(); a != nil {
			r.front.WriteTo(b, a.(net.Addr))
		}
	}
}

func TestAutoE2ESwitchAndFallback(t *testing.T) {
	echo := startEcho(t)
	scfg := &config.Server{Listen: "127.0.0.1:0", PSK: "auto-e2e", AuthWindow: 30, DialTimeout: 5, CC: "auto", Transport: "auto"}
	cert, err := scfg.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	aln, err := transport.ListenAuto(scfg.Listen, transport.ServerTLS(cert, "auto"))
	if err != nil {
		t.Fatal(err)
	}
	defer aln.Close()
	s := server.New(scfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go aln.Serve(ctx, s.Serve, s.Serve)
	relay := newAutoRelay(t, aln.Addr())
	c := New(&config.Client{Server: relay.front.LocalAddr().String(), PSK: "auto-e2e", SNI: "xu", Insecure: true, AuthWindow: 30, CC: "auto", Transport: "auto"})
	sln, err := socks5.Listen("127.0.0.1:0", func(addr string) (io.ReadWriteCloser, error) { return c.dial(ctx, addr) })
	if err != nil {
		t.Fatal(err)
	}
	defer sln.Close()
	if err := echoOnce(t, sln.Addr().String(), echo); err != nil {
		t.Fatal(err)
	}
	relay.loss.Store(100) // 每个方向 10%，远高于 2% 阈值
	deadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		mode := c.mode
		c.mu.Unlock()
		if mode == "udpfec" {
			break
		}
		if err := echoOnce(t, sln.Addr().String(), echo); err != nil {
			t.Logf("during loss: %v", err)
		}
		time.Sleep(250 * time.Millisecond)
	}
	c.mu.Lock()
	mode := c.mode
	c.mu.Unlock()
	if mode != "udpfec" {
		t.Fatalf("auto did not switch, mode=%s", mode)
	}
	if err := echoOnce(t, sln.Addr().String(), echo); err != nil {
		t.Fatal(err)
	}
	// 切断新 FEC 会话；SOCKS 新请求必须重建 QUIC，而不是永久卡在 FEC。
	c.mu.Lock()
	current := c.conn
	c.mu.Unlock()
	current.CloseWithError(0, "test reconnect")
	relay.loss.Store(0)
	if err := echoOnce(t, sln.Addr().String(), echo); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	mode = c.mode
	c.mu.Unlock()
	if mode != "quic" {
		t.Fatalf("reconnect did not return to quic: %s", mode)
	}
}

func echoOnce(t *testing.T, proxy, echo string) error {
	t.Helper()
	conn := socksConnect(t, proxy, echo)
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	msg := []byte("auto transport verified")
	if _, err := conn.Write(msg); err != nil {
		return err
	}
	got := make([]byte, len(msg))
	_, err := io.ReadFull(conn, got)
	return err
}

func TestAutoE2EFallbackToQUIC(t *testing.T) {
	echo := startEcho(t)
	scfg := &config.Server{Listen: "127.0.0.1:0", PSK: "auto-clean", AuthWindow: 30, DialTimeout: 5, CC: "auto", Transport: "auto"}
	cert, err := scfg.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	aln, err := transport.ListenAuto(scfg.Listen, transport.ServerTLS(cert, "auto"))
	if err != nil {
		t.Fatal(err)
	}
	defer aln.Close()
	s := server.New(scfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go aln.Serve(ctx, s.Serve, s.Serve)
	c := New(&config.Client{Server: aln.Addr().String(), PSK: "auto-clean", SNI: "xu", Insecure: true, AuthWindow: 30, CC: "auto", Transport: "auto"})
	if err := c.autoSessionLocked(ctx); err != nil {
		t.Fatal(err)
	}
	next, err := c.negotiate(ctx, c.conn, true)
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.conn, c.mode = next, "udpfec"
	c.mu.Unlock()
	c.seq++
	go c.monitor(ctx, next, true, c.seq)
	deadline := time.Now().Add(85 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		mode := c.mode
		c.mu.Unlock()
		if mode == "quic" {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	c.mu.Lock()
	mode := c.mode
	c.mu.Unlock()
	if mode != "quic" {
		t.Fatalf("clean path did not return to quic: %s", mode)
	}
	if err := echoOnce(t, func() string {
		ln, err := socks5.Listen("127.0.0.1:0", func(addr string) (io.ReadWriteCloser, error) { return c.dial(ctx, addr) })
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ln.Close() })
		return ln.Addr().String()
	}(), echo); err != nil {
		t.Fatal(err)
	}
}

func TestAutoLegacyServerStaysQUIC(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	scfg := &config.Server{Listen: "127.0.0.1:0", PSK: "legacy", AuthWindow: 30, DialTimeout: 5, Transport: "quic"}
	s := server.New(scfg)
	ln, err := s.Listen()
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go s.Serve(ctx, ln)
	c := New(&config.Client{Server: ln.Addr().String(), PSK: "legacy", SNI: "xu", Insecure: true, AuthWindow: 30, Transport: "auto"})
	if err := c.autoSessionLocked(ctx); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	mode, capable := c.mode, c.fecCap
	c.mu.Unlock()
	if mode != "quic" || capable {
		t.Fatalf("legacy capability: mode=%s capable=%v", mode, capable)
	}
	if _, err := c.connectMode(ctx, "auto", true); err == nil {
		t.Fatal("legacy server accepted udpfec")
	}
}

func TestCounterDeltaLatePacketAndZeroTraffic(t *testing.T) {
	var d counterDelta
	sent, lost := d.sample(100, 10)
	if sent != 100 || lost != 10 {
		t.Fatalf("first=%d/%d", lost, sent)
	}
	for range 4 {
		d.sample(100, 10)
	}
	sent, lost = d.sample(150, 5)
	if sent != 50 || lost > sent {
		t.Fatalf("late packet delta=%d/%d", lost, sent)
	}
	d.sample(150, 5)
	sent, lost = d.sample(150, 5)
	if sent != 0 || lost != 0 {
		t.Fatalf("zero traffic=%d/%d", lost, sent)
	}
}

func TestLossWindowInsufficientAndAsymmetric(t *testing.T) {
	w := lossWindow{}
	if _, ok := w.next(time.Now(), 10, 10, time.Second, proto.Metrics{}, false); ok {
		t.Fatal("insufficient samples must not switch")
	}
	w = lossWindow{}
	for i := 0; i < 5; i++ {
		_, ok := w.next(time.Now().Add(time.Duration(i)*autoSampleEvery), 1000, 0, 120*time.Millisecond,
			proto.Metrics{Packets: 1000, Lost: 50, RTTMillis: 120}, false)
		if i == 4 && !ok {
			t.Fatal("server-to-client loss alone must trigger FEC")
		}
	}
}
