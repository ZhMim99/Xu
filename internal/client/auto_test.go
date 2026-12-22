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

func feed(w *lossWindow, upLoss, downLoss float64) (upgraded bool) {
	start := time.Now()
	for i := range 30 {
		sent := uint32(i * 40)
		got := uint32(float64(sent) * (1 - upLoss))
		_, _, ok := w.next(start.Add(time.Duration(i)*autoSampleEvery),
			probeCounts{sent, got, uint32(float64(got) * (1 - downLoss))})
		upgraded = upgraded || ok
	}
	return upgraded
}

func TestProbeTrackerReorderedEchoes(t *testing.T) {
	var tracker probeTracker
	tracker.add(proto.Probe{Seq: 10, Received: 10})
	tracker.add(proto.Probe{Seq: 9, Received: 11}) // seq 10 的回显丢失后，seq 9 迟到
	got := tracker.snapshot()
	if got != (probeCounts{sent: 11, peerGot: 11, echoed: 2}) {
		t.Fatalf("snapshot=%+v", got)
	}
	tracker.add(proto.Probe{Seq: 8, Received: 11}) // 重复/更旧回显不得增加下行计数
	if tracker.snapshot() != got {
		t.Fatalf("stale echo changed snapshot: %+v", tracker.snapshot())
	}
	tracker.add(proto.Probe{Seq: 13, Received: 12}) // seq 12 上行丢失
	got = tracker.snapshot()
	if got != (probeCounts{sent: 13, peerGot: 12, echoed: 3}) {
		t.Fatalf("loss snapshot=%+v", got)
	}
}

func TestLossWindow(t *testing.T) {
	for _, c := range []struct {
		up, down float64
		want     bool
	}{{0, 0, false}, {0.005, 0.005, false}, {0.05, 0, true}, {0, 0.05, true}} {
		if got := feed(&lossWindow{}, c.up, c.down); got != c.want {
			t.Fatalf("up=%v down=%v: upgrade=%v", c.up, c.down, got)
		}
	}
	if feed(&lossWindow{lastSwitch: time.Now()}, 0.1, 0.1) {
		t.Fatal("ignored switch hold")
	}
}

// lossPacketConn 在服务端 socket 上按方向丢包。WriteTo 保留 QUIC 给出的真实
// 客户端地址，因此旧 QUIC 与新 FEC 会话并行时不会像单地址中继那样串包。
type lossPacketConn struct {
	pc   *net.UDPConn
	loss atomic.Uint64 // 千分比
}

func (c *lossPacketConn) drop() bool {
	return rand.Float64() < float64(c.loss.Load())/1000
}

func (c *lossPacketConn) ReadFrom(b []byte) (int, net.Addr, error) {
	for {
		n, a, err := c.pc.ReadFrom(b)
		if err != nil || !c.drop() {
			return n, a, err
		}
	}
}

func (c *lossPacketConn) WriteTo(b []byte, a net.Addr) (int, error) {
	if c.drop() {
		return len(b), nil
	}
	return c.pc.WriteTo(b, a)
}
func (c *lossPacketConn) Close() error                       { return c.pc.Close() }
func (c *lossPacketConn) LocalAddr() net.Addr                { return c.pc.LocalAddr() }
func (c *lossPacketConn) SetDeadline(t time.Time) error      { return c.pc.SetDeadline(t) }
func (c *lossPacketConn) SetReadDeadline(t time.Time) error  { return c.pc.SetReadDeadline(t) }
func (c *lossPacketConn) SetWriteDeadline(t time.Time) error { return c.pc.SetWriteDeadline(t) }
func (c *lossPacketConn) SetReadBuffer(n int) error          { return c.pc.SetReadBuffer(n) }
func (c *lossPacketConn) SetWriteBuffer(n int) error         { return c.pc.SetWriteBuffer(n) }

func TestAutoE2ESwitchAndFallback(t *testing.T) {
	echo := startEcho(t)
	scfg := &config.Server{Listen: "127.0.0.1:0", PSK: "auto-e2e", AuthWindow: 30, DialTimeout: 5, CC: "auto", Transport: "auto"}
	cert, err := scfg.TLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	udp, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	loss := &lossPacketConn{pc: udp}
	aln, err := transport.ListenAutoConn(loss, transport.ServerTLS(cert, "auto"))
	if err != nil {
		t.Fatal(err)
	}
	defer aln.Close()
	s := server.New(scfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go aln.Serve(ctx, s.Serve, s.Serve)
	c := New(&config.Client{Server: udp.LocalAddr().String(), PSK: "auto-e2e", SNI: "xu", Insecure: true, AuthWindow: 30, CC: "auto", Transport: "auto"})
	sln, err := socks5.Listen("127.0.0.1:0", func(addr string) (io.ReadWriteCloser, error) { return c.dial(ctx, addr) })
	if err != nil {
		t.Fatal(err)
	}
	defer sln.Close()
	if err := echoOnce(t, sln.Addr().String(), echo); err != nil {
		t.Fatal(err)
	}
	// 旧 QUIC 长连接在切换期间持续传输，验证切换不会中断已有直播流。
	old := socksConnect(t, sln.Addr().String(), echo)
	defer old.Close()
	loss.loss.Store(100) // 每个方向 10%，远高于 2% 阈值
	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		mode := c.mode
		c.mu.Unlock()
		if mode == "udpfec" {
			break
		}
		old.SetDeadline(time.Now().Add(10 * time.Second))
		if _, err := old.Write([]byte("old")); err != nil {
			t.Fatalf("old stream write during switch: %v", err)
		}
		got := make([]byte, 3)
		if _, err := io.ReadFull(old, got); err != nil {
			t.Fatalf("old stream read during switch: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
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
	// 三路长连接（一条旧 QUIC + 两条新 FEC）必须跨过控制帧的 10 秒读取期限；
	// 修复前会被服务端全部截断。
	conns := []net.Conn{old}
	for range 2 {
		conns = append(conns, socksConnect(t, sln.Addr().String(), echo))
		defer conns[len(conns)-1].Close()
	}
	time.Sleep(12 * time.Second)
	for i, conn := range conns {
		conn.SetDeadline(time.Now().Add(10 * time.Second))
		msg := []byte{byte(i), 'a', 'u', 't', 'o'}
		if _, err := conn.Write(msg); err != nil {
			t.Fatalf("stream %d write after 12s: %v", i, err)
		}
		got := make([]byte, len(msg))
		if _, err := io.ReadFull(conn, got); err != nil {
			t.Fatalf("stream %d read after 12s: %v", i, err)
		}
	}
	// 切断新 FEC 会话；SOCKS 新请求必须重建 QUIC，而不是永久卡在 FEC。
	c.mu.Lock()
	current := c.conn
	c.mu.Unlock()
	current.CloseWithError(0, "test reconnect")
	loss.loss.Store(0)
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

func TestAutoFECStaysUntilReconnect(t *testing.T) {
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
	// 升级后不再启动探测/报告，更不能用修复后的 QUIC 丢包触发降级。
	time.Sleep(3 * time.Second)
	c.mu.Lock()
	mode := c.mode
	c.mu.Unlock()
	if mode != "udpfec" {
		t.Fatalf("FEC downgraded on repaired QUIC loss: %s", mode)
	}
	next.CloseWithError(0, "test reconnect")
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
	c.mu.Lock()
	mode = c.mode
	c.mu.Unlock()
	if mode != "quic" {
		t.Fatalf("reconnect did not return to quic: %s", mode)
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
