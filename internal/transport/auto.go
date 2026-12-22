package transport

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/sagernet/quic-go"

	"xu/internal/fecconn"
)

const demuxQueue = 8192

type demuxPacket = fecconn.DemuxPacket

// demuxConn 是某类协议的统一接收队列。普通 QUIC 与 FEC 各有独立 Transport，
// 由 quic-go 自己按 Connection ID 管理连接，避免按客户端地址拆分会话。
type demuxConn struct {
	addr net.Addr
	pc   net.PacketConn
	in   chan demuxPacket
	done chan struct{}
}

func (c *demuxConn) ReadFrom(b []byte) (int, net.Addr, error) {
	select {
	case p := <-c.in:
		return copy(b, p.B), p.Addr, nil
	case <-c.done:
		return 0, nil, net.ErrClosed
	}
}
func (c *demuxConn) WriteTo(b []byte, a net.Addr) (int, error) { return c.pc.WriteTo(b, a) }
func (c *demuxConn) Close() error                              { return nil }
func (c *demuxConn) LocalAddr() net.Addr                       { return c.addr }
func (c *demuxConn) SetDeadline(t time.Time) error             { return c.pc.SetWriteDeadline(t) }
func (c *demuxConn) SetReadDeadline(t time.Time) error         { return nil }
func (c *demuxConn) SetWriteDeadline(t time.Time) error        { return c.pc.SetWriteDeadline(t) }
func (c *demuxConn) SetReadBuffer(n int) error {
	if b, ok := c.pc.(interface{ SetReadBuffer(int) error }); ok {
		return b.SetReadBuffer(n)
	}
	return nil
}
func (c *demuxConn) SetWriteBuffer(n int) error {
	if b, ok := c.pc.(interface{ SetWriteBuffer(int) error }); ok {
		return b.SetWriteBuffer(n)
	}
	return nil
}

type demuxListener struct {
	pc      net.PacketConn
	plain   *demuxConn
	fec     *demuxConn
	plainIn chan demuxPacket
	fecIn   chan demuxPacket
	done    chan struct{}
	once    sync.Once
}

func (d *demuxListener) readLoop() {
	buf := make([]byte, 65536)
	for {
		n, a, err := d.pc.ReadFrom(buf)
		if err != nil {
			d.Close()
			return
		}
		if n == 0 {
			continue
		}
		out := d.plainIn
		if n >= fecconn.HeaderLen() && fecconn.ValidType(buf[0]) {
			out = d.fecIn
		}
		select {
		case out <- demuxPacket{B: append([]byte(nil), buf[:n]...), Addr: a}:
		default: // 队列满等同丢包，交给 QUIC/FEC 恢复
		}
	}
}

func (d *demuxListener) Close() error {
	var err error
	d.once.Do(func() {
		close(d.done)
		err = d.pc.Close()
	})
	return err
}

// AutoListener 在同一 UDP 端口接受纯 QUIC 与 QUIC-over-FEC。
// 两个 Transport 共享 socket，但握手、Connection ID 和连接状态彼此独立。
type AutoListener struct {
	Plain *quic.Listener
	FEC   *quic.Listener
	demux *demuxListener
	once  sync.Once
}

func ListenAuto(addr string, tlsConf *tls.Config) (*AutoListener, error) {
	ua, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		return nil, err
	}
	pc, err := net.ListenUDP("udp", ua)
	if err != nil {
		return nil, err
	}
	ln, err := ListenAutoConn(pc, tlsConf)
	if err != nil {
		pc.Close()
		return nil, err
	}
	return ln, nil
}

// ListenAutoConn 与 ListenAuto 相同，但允许调用方注入 PacketConn。
// 测试用它按方向丢包，同时保留每个回包的真实目标地址。
func ListenAutoConn(pc net.PacketConn, tlsConf *tls.Config) (*AutoListener, error) {
	d := &demuxListener{pc: pc, plainIn: make(chan demuxPacket, demuxQueue),
		fecIn: make(chan demuxPacket, demuxQueue), done: make(chan struct{})}
	d.plain = &demuxConn{addr: pc.LocalAddr(), pc: pc, in: d.plainIn, done: d.done}
	d.fec = &demuxConn{addr: pc.LocalAddr(), pc: pc, in: d.fecIn, done: d.done}
	fpc := fecconn.NewDemux(d.fec, d.fecIn)
	pt, ft := &quic.Transport{Conn: d.plain}, &quic.Transport{Conn: fpc}
	a := &AutoListener{demux: d}
	var err error
	a.Plain, err = pt.Listen(tlsConf, quicConfig())
	if err != nil {
		return nil, err
	}
	a.FEC, err = ft.Listen(tlsConf, fecQUICConfig())
	if err != nil {
		a.Plain.Close()
		return nil, err
	}
	go d.readLoop()
	return a, nil
}

func (a *AutoListener) Addr() net.Addr { return a.demux.pc.LocalAddr() }
func (a *AutoListener) Close() error {
	var err error
	a.once.Do(func() {
		err = errors.Join(a.Plain.Close(), a.FEC.Close(), a.demux.Close())
	})
	return err
}

func (a *AutoListener) Serve(ctx context.Context, plain, fec func(context.Context, *quic.Listener) error) error {
	errCh := make(chan error, 2)
	go func() { errCh <- plain(ctx, a.Plain) }()
	go func() { errCh <- fec(ctx, a.FEC) }()
	err := <-errCh
	a.Close()
	err2 := <-errCh
	if ctx.Err() != nil {
		return nil
	}
	return errors.Join(err, err2)
}
