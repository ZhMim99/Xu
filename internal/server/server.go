// Package server 实现 xu 服务端：QUIC 监听 → PSK 认证 → 按流拨号目标 → 转发。
package server

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"sync"
	"time"

	"github.com/sagernet/quic-go"

	"xu/internal/auth"
	"xu/internal/fecmux"
	"xu/internal/config"
	"xu/internal/proto"
	"xu/internal/transport"
)

type Server struct {
	cfg   *config.Server
	cache *auth.ReplayCache
}

func New(cfg *config.Server) *Server {
	return &Server{cfg: cfg, cache: auth.NewReplayCache(cfg.AuthWindowDur())}
}

// Listen 建立 QUIC 监听（测试可借此获取实际端口）。
func (s *Server) Listen() (*quic.Listener, error) {
	cert, err := s.cfg.TLSCertificate()
	if err != nil {
		return nil, err
	}
	listen := transport.Listen
	if s.cfg.Transport == "udpfec" {
		listen = transport.ListenFEC
	}
	return listen(s.cfg.Listen, transport.ServerTLS(cert))
}

// Serve 在既有监听上运行主循环。
func (s *Server) Serve(ctx context.Context, ln *quic.Listener) error {
	defer ln.Close()
	log.Printf("xu server listening on %s (QUIC/TLS1.3, ALPN=%s)", ln.Addr(), transport.ALPN)
	go func() { <-ctx.Done(); ln.Close() }()
	for {
		conn, err := ln.Accept(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		transport.SetCC(conn, s.cfg.CC, s.cfg.DownMbps)
		go s.handleConn(ctx, conn)
	}
}

func (s *Server) Run(ctx context.Context) error {
	ln, err := s.Listen()
	if err != nil {
		return err
	}
	return s.Serve(ctx, ln)
}

func (s *Server) handleConn(ctx context.Context, conn *quic.Conn) {
	defer conn.CloseWithError(0, "")
	// 首条流必须是认证流
	stream, err := conn.AcceptStream(ctx)
	if err != nil {
		return
	}
	stream.SetDeadline(time.Now().Add(10 * time.Second))
	status, verr := auth.Verify(stream, []byte(s.cfg.PSK), s.cfg.AuthWindowDur(), s.cache)
	stream.Write([]byte{status})
	if verr != nil {
		log.Printf("auth rejected from %s: %v", conn.RemoteAddr(), verr)
		return
	}
	stream.Close()
	log.Printf("client authenticated: %s", conn.RemoteAddr())
	var wg sync.WaitGroup
	// FEC 数据报通道（与 QUIC stream 并存，客户端按需选用）
	mux := fecmux.NewOverQUIC(ctx, conn, false)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			ch, err := mux.Accept(ctx)
			if err != nil {
				return
			}
			wg.Add(1)
			go func() { defer wg.Done(); s.handleRW(ch) }()
		}
	}()
	for {
		st, err := conn.AcceptStream(ctx)
		if err != nil {
			break
		}
		wg.Add(1)
		go func() { defer wg.Done(); s.handleRW(st) }()
	}
	mux.Close()
	wg.Wait()
}

func (s *Server) handleRW(st io.ReadWriteCloser) {
	defer st.Close()
	if qs, ok := st.(*quic.Stream); ok {
		qs.SetDeadline(time.Now().Add(10 * time.Second))
	}
	cmd, addr, err := proto.ReadRequest(st)
	if err != nil || cmd != proto.CmdConnect {
		proto.WriteResponse(st, proto.StatusCmdNotSupported)
		return
	}
	if qs, ok := st.(*quic.Stream); ok {
		qs.SetDeadline(time.Time{})
	}
	target, err := net.DialTimeout("tcp", addr, s.cfg.DialTimeoutDur())
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			proto.WriteResponse(st, proto.StatusGeneralFailure)
		} else {
			proto.WriteResponse(st, proto.StatusConnRefused)
		}
		return
	}
	defer target.Close()
	if err := proto.WriteResponse(st, proto.StatusOK); err != nil {
		return
	}
	done := make(chan struct{}, 2)
	go func() { io.Copy(target, st); target.Close(); st.Close(); done <- struct{}{} }()
	go func() { io.Copy(st, target); st.Close(); target.Close(); done <- struct{}{} }()
	<-done
	<-done
}