// Package client 实现 xu 客户端：本地 SOCKS5 → 单条 QUIC 连接多流 → 远端拨号。
// 连接断开后自动重连（惰性重拨，下一条请求触发）。
package client

import (
	"context"
	"fmt"
	"io"
	"log"
	"sync"
	"time"

	"github.com/sagernet/quic-go"

	"xu/internal/auth"
	"xu/internal/config"
	"xu/internal/fecmux"
	"xu/internal/proto"
	"xu/internal/socks5"
	"xu/internal/transport"
)

type Client struct {
	cfg *config.Client

	mu     sync.Mutex
	conn   *quic.Conn
	mux    *fecmux.Mux
	mode   string // auto 模式下实际通道：quic / udpfec
	fecCap bool   // 服务端 ALPN 已确认支持 udpfec
	seq    uint64 // 每次新会话递增，拒绝旧监控覆盖重连后的状态

	handshakeTimeout time.Duration
}

func New(cfg *config.Client) *Client {
	mode := cfg.Transport
	if mode == "" {
		mode = "quic"
	}
	return &Client{cfg: cfg, mode: mode, handshakeTimeout: 15 * time.Second}
}

// session 返回可用的已认证 QUIC 连接，必要时重拨。
func (c *Client) session(ctx context.Context) (*quic.Conn, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != nil {
		select {
		case <-c.conn.Context().Done():
			c.conn = nil
			c.mux = nil
		default:
			if c.cfg.Transport == "auto" && !transport.NegotiatedAuto(c.conn) {
				return c.conn, nil
			}
			select {
			case <-time.After(10 * time.Millisecond):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if c.conn != nil {
				select {
				case <-c.conn.Context().Done():
				default:
					return c.conn, nil
				}
			}
		}
	}
	if c.cfg.Transport == "auto" {
		if err := c.autoSessionLocked(ctx); err != nil {
			return nil, err
		}
		return c.conn, nil
	}
	conn, err := c.connect(ctx, c.cfg.Transport == "udpfec")
	if err != nil {
		return nil, err
	}
	c.conn = conn
	if c.cfg.Transport == "fec" {
		c.mux = fecmux.NewOverQUIC(ctx, conn, true)
		log.Printf("xu client transport=fec (deprecated datagram+FEC)")
	}
	return conn, nil
}

func (c *Client) autoSessionLocked(ctx context.Context) error {
	// 重连先回到 QUIC：快速、兼容，且能重新确认服务端能力。
	conn, err := c.connectMode(ctx, "auto", false)
	if err != nil {
		return err
	}
	return c.activateAuto(ctx, conn)
}

func (c *Client) activateAuto(ctx context.Context, conn *quic.Conn) error {
	c.seq++
	c.conn, c.mode, c.fecCap = conn, "quic", transport.NegotiatedAuto(conn)
	if !c.fecCap {
		log.Printf("xu auto: server negotiated legacy ALPN; staying on quic")
	} else {
		log.Printf("xu auto: server supports quic+udpfec; measuring live traffic")
		go c.monitor(ctx, conn, false, c.seq)
	}
	return nil
}

func (c *Client) connect(ctx context.Context, fec bool) (*quic.Conn, error) {
	mode := c.cfg.Transport
	if fec {
		mode = "auto" // 用 ALPNAuto 验证自动服务端，旧服务端不会误入 FEC。
	}
	return c.connectMode(ctx, mode, fec)
}

func (c *Client) connectMode(ctx context.Context, mode string, fec bool) (*quic.Conn, error) {
	// 高丢包线路上的 QUIC 握手与认证重传可能超过 10 秒；过短会让自动升级反复失败。
	const authTimeout = 20 * time.Second
	dialCtx, cancel := context.WithTimeout(ctx, authTimeout)
	defer cancel()
	dial := transport.Dial
	if fec {
		dial = transport.DialFEC
	}
	conn, err := dial(dialCtx, c.cfg.Server, transport.ClientTLS(c.cfg.SNI, c.cfg.Insecure, mode))
	if err != nil {
		return nil, fmt.Errorf("dial server: %w", err)
	}
	transport.SetCC(conn, c.cfg.CC, c.cfg.UpMbps)
	st, err := conn.OpenStreamSync(dialCtx)
	if err != nil {
		conn.CloseWithError(1, "auth stream")
		return nil, fmt.Errorf("open auth stream: %w", err)
	}
	st.SetDeadline(time.Now().Add(authTimeout))
	if err := auth.WriteAuth(st, []byte(c.cfg.PSK)); err != nil {
		conn.CloseWithError(1, "auth write")
		return nil, fmt.Errorf("auth write: %w", err)
	}
	resp := make([]byte, 1)
	if _, err := io.ReadFull(st, resp); err != nil {
		conn.CloseWithError(1, "auth read")
		return nil, fmt.Errorf("auth read: %w", err)
	}
	st.Close()
	if resp[0] != auth.RespOK {
		conn.CloseWithError(1, "auth denied")
		return nil, fmt.Errorf("server rejected auth (code %d): 检查 psk/时钟偏差", resp[0])
	}
	log.Printf("xu client connected to %s (authenticated, transport=%s)", c.cfg.Server, map[bool]string{true: "udpfec", false: "quic"}[fec])
	return conn, nil
}

// dial 通过隧道打开一条到 addr 的流。CONNECT 握手失败时废弃当前会话并重试一次，
// 避免“QUIC 连接仍存活、但新流永远没有响应”时把 SOCKS 请求永久卡死。
func (c *Client) dial(ctx context.Context, addr string) (io.ReadWriteCloser, error) {
	for attempt := 0; attempt < 2; attempt++ {
		st, conn, err := c.openProxyStream(ctx)
		if err != nil {
			return nil, err
		}
		err = proto.WriteRequest(st, proto.CmdConnect, addr)
		var status byte
		if err == nil {
			status, err = proto.ReadResponse(st)
		}
		if err != nil {
			st.Close()
			if attempt == 0 && c.resetSession(conn) {
				log.Printf("xu tunnel: %s handshake failed on current session, reconnecting once: %v", addr, err)
				continue
			}
			return nil, fmt.Errorf("tunnel handshake %s: %w", addr, err)
		}
		if qs, ok := st.(*quic.Stream); ok {
			qs.SetDeadline(time.Time{})
		}
		if status != proto.StatusOK {
			st.Close()
			return nil, fmt.Errorf("remote dial %s failed (status %d)", addr, status)
		}
		return st, nil
	}
	return nil, fmt.Errorf("tunnel handshake %s: reconnect failed", addr)
}

func (c *Client) openProxyStream(ctx context.Context) (io.ReadWriteCloser, *quic.Conn, error) {
	conn, err := c.session(ctx)
	if err != nil {
		return nil, nil, err
	}
	if c.cfg.Transport == "fec" {
		c.mu.Lock()
		mux := c.mux
		c.mu.Unlock()
		if mux == nil {
			return nil, conn, fmt.Errorf("fec mux not ready")
		}
		ch, err := mux.Open()
		return ch, conn, err
	}
	qst, err := conn.OpenStreamSync(ctx)
	if err != nil {
		if !c.resetSession(conn) {
			return nil, conn, err
		}
		conn, err = c.session(ctx)
		if err != nil {
			return nil, nil, err
		}
		qst, err = conn.OpenStreamSync(ctx)
		if err != nil {
			return nil, conn, err
		}
	}
	qst.SetDeadline(time.Now().Add(c.handshakeTimeout))
	return qst, conn, nil
}

// resetSession 仅废弃仍是当前会话的连接，并让旧自动监控立即失效。
func (c *Client) resetSession(conn *quic.Conn) bool {
	c.mu.Lock()
	if c.conn != conn {
		c.mu.Unlock()
		return false
	}
	c.conn, c.mux = nil, nil
	c.seq++
	if c.cfg.Transport == "auto" {
		c.mode = "quic"
	}
	c.mu.Unlock()
	conn.CloseWithError(1, "proxy stream unresponsive")
	return true
}

// Run 启动本地 SOCKS5 入口，阻塞直到 ctx 结束。
func (c *Client) Run(ctx context.Context) error {
	ln, err := socks5.Listen(c.cfg.SOCKS5, func(addr string) (io.ReadWriteCloser, error) {
		return c.dial(ctx, addr)
	})
	if err != nil {
		return err
	}
	defer ln.Close()
	log.Printf("xu client SOCKS5 listening on %s → %s (transport: %s)", c.cfg.SOCKS5, c.cfg.Server, c.cfg.Transport)
	if _, err := c.session(ctx); err != nil {
		log.Printf("warning: initial connect failed (将在首个请求时重试): %v", err)
	}
	<-ctx.Done()
	c.mu.Lock()
	if c.conn != nil {
		c.conn.CloseWithError(0, "shutdown")
	}
	c.mu.Unlock()
	return nil
}
