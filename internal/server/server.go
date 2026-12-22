// Package server 实现 xu 服务端：QUIC 监听 → PSK 认证 → 按流拨号目标 → 转发。
package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net"
	"sync"
	"time"

	"github.com/sagernet/quic-go"

	"xu/internal/auth"
	"xu/internal/config"
	"xu/internal/fecmux"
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
	return listen(s.cfg.Listen, transport.ServerTLS(cert, s.cfg.Transport))
}

// Serve 在既有监听上运行主循环。
func (s *Server) Serve(ctx context.Context, ln *quic.Listener) error {
	return s.serve(ctx, ln, s.cfg.Transport == "udpfec")
}

func (s *Server) serve(ctx context.Context, ln *quic.Listener, fec bool) error {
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
		go s.handleConn(ctx, conn, fec)
	}
}

func (s *Server) Run(ctx context.Context) error {
	if s.cfg.Transport == "auto" {
		cert, err := s.cfg.TLSCertificate()
		if err != nil {
			return err
		}
		ln, err := transport.ListenAuto(s.cfg.Listen, transport.ServerTLS(cert, "auto"))
		if err != nil {
			return err
		}
		log.Printf("xu auto server listening on %s (QUIC + UDPFEC, one UDP port)", ln.Addr())
		return ln.Serve(ctx,
			func(ctx context.Context, l *quic.Listener) error { return s.serve(ctx, l, false) },
			func(ctx context.Context, l *quic.Listener) error { return s.serve(ctx, l, true) })
	}
	ln, err := s.Listen()
	if err != nil {
		return err
	}
	return s.Serve(ctx, ln)
}

func (s *Server) handleConn(ctx context.Context, conn *quic.Conn, fec bool) {
	defer conn.CloseWithError(0, "")
	// 首条流必须是认证流
	stream, err := conn.AcceptStream(ctx)
	if err != nil {
		return
	}
	// 与客户端一致：高丢包线路的认证帧可能因重传超过 10 秒。
	stream.SetDeadline(time.Now().Add(20 * time.Second))
	status, verr := auth.Verify(stream, []byte(s.cfg.PSK), s.cfg.AuthWindowDur(), s.cache)
	stream.Write([]byte{status})
	if verr != nil {
		log.Printf("auth rejected from %s: %v", conn.RemoteAddr(), verr)
		return
	}
	stream.Close()
	log.Printf("client authenticated: %s", conn.RemoteAddr())
	if transport.NegotiatedAuto(conn) {
		s.handleAutoConn(ctx, conn, fec)
		return
	}
	s.handleLegacyConn(ctx, conn)
}

func (s *Server) handleAutoConn(ctx context.Context, conn *quic.Conn, fec bool) {
	var wg sync.WaitGroup
	defer wg.Wait()
	go echoProbes(ctx, conn)
	for {
		st, err := conn.AcceptStream(ctx)
		if err != nil {
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.handleControl(st, conn, fec)
		}()
	}
}

// echoProbes 回显丢包探测，附带累计收到数，供客户端分别计算上下行丢包。
func echoProbes(ctx context.Context, conn *quic.Conn) {
	var received uint32
	for {
		b, err := conn.ReceiveDatagram(ctx)
		if err != nil {
			return
		}
		if p, ok := proto.DecodeProbe(b); ok {
			received++
			p.Received = received
			_ = conn.SendDatagram(proto.EncodeProbe(p))
		}
	}
}

func (s *Server) handleControl(st *quic.Stream, conn *quic.Conn, fec bool) bool {
	st.SetDeadline(time.Now().Add(10 * time.Second))
	head := make([]byte, 2)
	if _, err := io.ReadFull(st, head); err != nil {
		st.Close()
		return true
	}
	if head[0] != proto.Version {
		_ = proto.WriteResponse(st, proto.StatusGeneralFailure)
		st.Close()
		return true
	}
	switch head[1] {
	case proto.CmdMetrics:
		_, err := proto.ReadMetrics(io.MultiReader(bytes.NewReader(head), st))
		if err != nil {
			st.Close()
			return true
		}
		stats := conn.ConnectionStats()
		_ = proto.WriteMetrics(st, proto.Metrics{Packets: stats.PacketsSent, Lost: stats.PacketsLost,
			RTTMillis: uint32(stats.SmoothedRTT / time.Millisecond), FEC: fec})
		st.Close()
		return true
	case proto.CmdSwitch:
		want, err := proto.ReadSwitch(io.MultiReader(bytes.NewReader(head), st))
		if err == nil {
			// 新通道自身已经通过 TLS+PSK；返回确认后客户端才替换会话。
			err = proto.WriteSwitchAck(st)
			log.Printf("xu auto: switch acknowledged client=%s udpfec=%v", conn.RemoteAddr(), want)
		}
		st.Close()
		return true
	default:
		s.handleRW(&prefixStream{Stream: st, r: io.MultiReader(bytes.NewReader(head), st)})
		return true
	}
}

type prefixStream struct {
	*quic.Stream
	r io.Reader
}

func (s *prefixStream) Read(p []byte) (int, error) { return s.r.Read(p) }

func (s *Server) handleLegacyConn(ctx context.Context, conn *quic.Conn) {
	var wg sync.WaitGroup
	// 仅为旧 transport:fec 保留，auto/quic/udpfec 不启动废弃 DATAGRAM mux。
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
	// prefixStream 也实现 SetDeadline；不能只断言 *quic.Stream，否则 auto
	// 控制分流留下的 10 秒期限会泄漏到整条直播流并在约 10 秒后截断它。
	ds, hasDeadline := st.(interface{ SetDeadline(time.Time) error })
	if hasDeadline {
		ds.SetDeadline(time.Now().Add(10 * time.Second))
	}
	cmd, addr, err := proto.ReadRequest(st)
	if err != nil || cmd != proto.CmdConnect {
		proto.WriteResponse(st, proto.StatusCmdNotSupported)
		return
	}
	if hasDeadline {
		ds.SetDeadline(time.Time{})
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
