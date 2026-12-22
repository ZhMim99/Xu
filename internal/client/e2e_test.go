package client

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"xu/internal/config"
	"xu/internal/server"
	"xu/internal/socks5"
)

// startEcho 启动回显 TCP 服务。
func startEcho(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { io.Copy(c, c); c.Close() }()
		}
	}()
	return ln.Addr().String()
}

// startTunnel 启动 xu 服务端+客户端 SOCKS5，返回本地 SOCKS5 地址。
func startTunnel(t *testing.T, psk string) string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	scfg := &config.Server{Listen: "127.0.0.1:0", PSK: psk, AuthWindow: 30, DialTimeout: 5}
	s := server.New(scfg)
	ln, err := s.Listen()
	if err != nil {
		t.Fatal(err)
	}
	go s.Serve(ctx, ln)

	ccfg := &config.Client{Server: ln.Addr().String(), PSK: psk, SNI: "xu", Insecure: true, AuthWindow: 30}
	c := New(ccfg)
	sln, err := socks5.Listen("127.0.0.1:0", func(addr string) (io.ReadWriteCloser, error) {
		return c.dial(ctx, addr)
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sln.Close() })
	return sln.Addr().String()
}

// socksConnect 经 SOCKS5 建立到 target 的连接。
func socksConnect(t *testing.T, proxy, target string) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("tcp", proxy, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	c.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := c.Write([]byte{5, 1, 0}); err != nil {
		t.Fatal(err)
	}
	greet := make([]byte, 2)
	if _, err := io.ReadFull(c, greet); err != nil {
		t.Fatal(err)
	}
	if greet[0] != 5 || greet[1] != 0 {
		t.Fatalf("bad greeting reply %v", greet)
	}
	host, portStr, _ := net.SplitHostPort(target)
	ip := net.ParseIP(host).To4()
	var port int
	fmt.Sscanf(portStr, "%d", &port)
	req := []byte{5, 1, 0, 1}
	req = append(req, ip...)
	req = append(req, byte(port>>8), byte(port))
	if _, err := c.Write(req); err != nil {
		t.Fatal(err)
	}
	rep := make([]byte, 10)
	if _, err := io.ReadFull(c, rep); err != nil {
		t.Fatal(err)
	}
	if rep[1] != 0 {
		t.Fatalf("socks connect failed rep=%d", rep[1])
	}
	return c
}

func TestE2EEcho(t *testing.T) {
	echo := startEcho(t)
	proxy := startTunnel(t, "e2e-psk-1")
	c := socksConnect(t, proxy, echo)
	defer c.Close()
	payload := make([]byte, 1<<20) // 1 MiB 随机数据
	rand.Read(payload)
	go func() { c.Write(payload) }()
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(payload, got) {
		t.Fatal("echo mismatch")
	}
}

func TestE2EConcurrent(t *testing.T) {
	echo := startEcho(t)
	proxy := startTunnel(t, "e2e-psk-2")
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c := socksConnect(t, proxy, echo)
			defer c.Close()
			msg := bytes.Repeat([]byte{byte(i)}, 64*1024)
			go c.Write(msg)
			got := make([]byte, len(msg))
			if _, err := io.ReadFull(c, got); err != nil {
				errCh <- err
				return
			}
			if !bytes.Equal(msg, got) {
				errCh <- fmt.Errorf("stream %d mismatch", i)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

func TestE2EWrongPSK(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	scfg := &config.Server{Listen: "127.0.0.1:0", PSK: "right-psk", AuthWindow: 30, DialTimeout: 5}
	s := server.New(scfg)
	ln, err := s.Listen()
	if err != nil {
		t.Fatal(err)
	}
	go s.Serve(ctx, ln)
	c := New(&config.Client{Server: ln.Addr().String(), PSK: "wrong-psk", SNI: "xu", Insecure: true, AuthWindow: 30})
	if _, err := c.dial(ctx, "127.0.0.1:1"); err == nil {
		t.Fatal("wrong psk should be rejected")
	}
}