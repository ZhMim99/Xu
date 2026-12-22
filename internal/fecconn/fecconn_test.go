package fecconn_test

import (
	"context"
	"crypto/sha256"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sagernet/quic-go"

	"xu/internal/fecconn"
	"xu/internal/transport"
)

func udp(t testing.TB) *net.UDPConn {
	c, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	c.SetReadBuffer(8 << 20)
	c.SetWriteBuffer(8 << 20)
	return c
}

// relay 模拟双向随机丢包 + 单向延迟，并统计线上字节。
func relay(t testing.TB, server net.Addr, loss float64, delay time.Duration, wire *atomic.Int64) net.Addr {
	front, back := udp(t), udp(t)
	var client atomic.Value
	pipe := func(src *net.UDPConn, fwd func([]byte)) {
		type item struct {
			b  []byte
			at time.Time
		}
		q := make(chan item, 65536)
		go func() {
			for it := range q {
				time.Sleep(time.Until(it.at))
				fwd(it.b)
			}
		}()
		buf := make([]byte, 65536)
		for {
			n, a, err := src.ReadFrom(buf)
			if err != nil {
				close(q)
				return
			}
			if src == front {
				client.Store(a)
			}
			wire.Add(int64(n))
			if rand.Float64() >= loss {
				q <- item{append([]byte(nil), buf[:n]...), time.Now().Add(delay)}
			}
		}
	}
	go pipe(front, func(b []byte) { back.WriteTo(b, server) })
	go pipe(back, func(b []byte) { front.WriteTo(b, client.Load().(net.Addr)) })
	t.Cleanup(func() { front.Close(); back.Close() })
	return front.LocalAddr()
}

func run(t *testing.T, fec bool, cc string, loss float64, size int) {
	cert, _ := transport.GenerateSelfSigned("xu")
	cfg := &quic.Config{InitialPacketSize: 1200, DisablePathMTUDiscovery: true,
		InitialStreamReceiveWindow: 8 << 20, InitialConnectionReceiveWindow: 16 << 20}
	wrap := func() net.PacketConn {
		if fec {
			return fecconn.Wrap(udp(t))
		}
		return udp(t)
	}
	sc, cc2 := wrap(), wrap()
	defer sc.Close()
	defer cc2.Close()
	ln, err := quic.Listen(sc, transport.ServerTLS(cert), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var wire atomic.Int64
	addr := relay(t, sc.LocalAddr(), loss, 60*time.Millisecond, &wire)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()

	data := make([]byte, size)
	for i := range data {
		data[i] = byte(rand.Uint32())
	}
	go func() { // 服务端发送（下载方向）
		conn, err := ln.Accept(ctx)
		if err != nil {
			return
		}
		transport.SetCC(conn, cc, 0)
		st, err := conn.AcceptStream(ctx)
		if err != nil {
			return
		}
		io.ReadFull(st, make([]byte, 1))
		st.Write(data)
		st.Close()
	}()
	conn, err := quic.Dial(ctx, cc2, addr, transport.ClientTLS("xu", true), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseWithError(0, "")
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	st.Write([]byte{1})
	st.SetReadDeadline(time.Now().Add(30 * time.Second))
	h := sha256.New()
	n, err := io.Copy(h, st)
	el := time.Since(start).Seconds()
	t.Logf("fec=%-5v cc=%-5s loss=%2.0f%% %6.1f Mbit/s wire=x%.2f got=%d/%d err=%v",
		fec, cc, loss*100, float64(n)*8/el/1e6, float64(wire.Load())/float64(max(n, 1)), n, size, err)
	if err == nil && [32]byte(h.Sum(nil)) != sha256.Sum256(data) {
		t.Fatal("data mismatch")
	}
}

// 完整性：20% 丢包下数据必须逐字节一致。
func TestLossy(t *testing.T) { run(t, true, "bbr", 0.20, 512<<10) }

// XU_BENCH=1 go test -run Bench -v ./internal/fecconn
func TestBench(t *testing.T) {
	if os.Getenv("XU_BENCH") == "" {
		t.Skip("set XU_BENCH=1")
	}
	for _, loss := range []float64{0, 0.01, 0.05, 0.10, 0.20} {
		for _, cc := range []string{"bbr", "auto"} {
			run(t, false, cc, loss, 4<<20)
			run(t, true, cc, loss, 4<<20)
		}
	}
}

// 小请求耗时（从日志的 Mbit/s 反推）与丢包敏感的 cubic。
func TestBenchSmall(t *testing.T) {
	if os.Getenv("XU_BENCH") == "" {
		t.Skip("set XU_BENCH=1")
	}
	for _, loss := range []float64{0.05, 0.10} {
		for _, fec := range []bool{false, true} {
			run(t, fec, "cubic", loss, 4<<20)
			for i := 0; i < 8; i++ {
				run(t, fec, "bbr", loss, 64<<10)
			}
		}
	}
}
