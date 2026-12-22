package client

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"testing"
	"time"

	"xu/internal/config"
	"xu/internal/server"
	"xu/internal/socks5"
)

// TestE2EFEC 走真实 QUIC-over-UDPFEC 通道的端到端回显。
func TestE2EFEC(t *testing.T) {
	echo := startEcho(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	scfg := &config.Server{Listen: "127.0.0.1:0", PSK: "fec-e2e", AuthWindow: 30, DialTimeout: 5, Transport: "udpfec"}
	s := server.New(scfg)
	ln, err := s.Listen()
	if err != nil {
		t.Fatal(err)
	}
	go s.Serve(ctx, ln)

	ccfg := &config.Client{Server: ln.Addr().String(), PSK: "fec-e2e", SNI: "xu", Insecure: true, AuthWindow: 30, Transport: "udpfec"}
	c := New(ccfg)
	sln, err := socks5.Listen("127.0.0.1:0", func(addr string) (io.ReadWriteCloser, error) {
		return c.dial(ctx, addr)
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sln.Close() })

	conn := socksConnect(t, sln.Addr().String(), echo)
	defer conn.Close()
	payload := make([]byte, 512*1024)
	rand.Read(payload)
	go func() { conn.Write(payload) }()
	got := make([]byte, len(payload))
	conn.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(payload, got) {
		t.Fatal("fec e2e mismatch")
	}
	// 确认实际通道是 QUIC 下方的 udpfec，而非废弃 DATAGRAM mux。
	c.mu.Lock()
	hasMux := c.mux != nil
	c.mu.Unlock()
	if hasMux {
		t.Fatal("deprecated fec mux must not be active")
	}
}
