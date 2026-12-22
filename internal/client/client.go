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
	"xu/internal/fecmux"
	"xu/internal/config"
	"xu/internal/proto"
	"xu/internal/socks5"
	"xu/internal/transport"
)

type Client struct {
	cfg *config.Client

	mu   sync.Mutex
	conn *quic.Conn
	mux  *fecmux.Mux
}

func New(cfg *config.Client) *Client { return &Client{cfg: cfg} }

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
			return c.conn, nil
		}
	}
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	dial := transport.Dial
	if c.cfg.Transport == "udpfec" {
		dial = transport.DialFEC
	}
	conn, err := dial(dialCtx, c.cfg.Server, transport.ClientTLS(c.cfg.SNI, c.cfg.Insecure))
	if err != nil {
		return nil, fmt.Errorf("dial server: %w", err)
	}
	transport.SetCC(conn, c.cfg.CC, c.cfg.UpMbps)
	st, err := conn.OpenStreamSync(dialCtx)
	if err != nil {
		conn.CloseWithError(1, "auth stream")
		return nil, fmt.Errorf("open auth stream: %w", err)
	}
	st.SetDeadline(time.Now().Add(10 * time.Second))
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
	st.SetDeadline(time.Time{})
	log.Printf("xu client connected to %s (authenticated)", c.cfg.Server)
	c.conn = conn
	if c.cfg.Transport == "fec" {
		c.mux = fecmux.NewOverQUIC(ctx, conn, true)
		log.Printf("xu client transport=fec (datagram+FEC)")
	}
	return conn, nil
}

// dial 通过隧道打开一条到 addr 的流。
func (c *Client) dial(ctx context.Context, addr string) (io.ReadWriteCloser, error) {
	conn, err := c.session(ctx)
	if err != nil {
		return nil, err
	}
	var st io.ReadWriteCloser
	if c.cfg.Transport == "fec" {
		c.mu.Lock()
		mux := c.mux
		c.mu.Unlock()
		if mux == nil {
			return nil, fmt.Errorf("fec mux not ready")
		}
		ch, err := mux.Open()
		if err != nil {
			return nil, err
		}
		st = ch
	} else {
		qst, err := conn.OpenStreamSync(ctx)
		if err != nil {
			// 连接可能已失效：清缓存重试一次
			c.mu.Lock()
			if c.conn == conn {
				c.conn = nil
				c.mux = nil
			}
			c.mu.Unlock()
			conn, err = c.session(ctx)
			if err != nil {
				return nil, err
			}
			qst, err = conn.OpenStreamSync(ctx)
			if err != nil {
				return nil, err
			}
		}
		qst.SetDeadline(time.Now().Add(15 * time.Second))
		st = qst
	}
	if err := proto.WriteRequest(st, proto.CmdConnect, addr); err != nil {
		st.Close()
		return nil, err
	}
	status, err := proto.ReadResponse(st)
	if err != nil {
		st.Close()
		return nil, err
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

// Run 启动本地 SOCKS5 入口，阻塞直到 ctx 结束。
func (c *Client) Run(ctx context.Context) error {
	ln, err := socks5.Listen(c.cfg.SOCKS5, func(addr string) (io.ReadWriteCloser, error) {
		return c.dial(ctx, addr)
	})
	if err != nil {
		return err
	}
	defer ln.Close()
	log.Printf("xu client SOCKS5 listening on %s → %s", c.cfg.SOCKS5, c.cfg.Server)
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