// Package fecmux 在单条 QUIC 连接的 DATAGRAM 上复用多条 fecchan 可靠流。
// 线格式: streamID(4,BE) + fecchan 帧。streamID=0 保留给控制（OPEN/请求）。
// OPEN 流程: 客户端分配奇数 streamID，经 control 流发 proto 请求；
// 服务端 Accept 到新 streamID 的首帧时回调上层建目标连接。
package fecmux

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"sync"

	"github.com/sagernet/quic-go"

	"xu/internal/fecchan"
)

type DatagramConn interface {
	SendDatagram([]byte) error
	ReceiveDatagram(context.Context) ([]byte, error)
}

type Mux struct {
	conn DatagramConn
	ctx  context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	streams map[uint32]*fecchan.Channel
	nextID  uint32 // 客户端奇数 / 服务端偶数
	isClient bool

	acceptCh chan *fecchan.Channel
	closed   bool
}

// New 创建复用器。isClient 决定 streamID 奇偶。onAccept 服务端用（可 nil）。
func New(parent context.Context, conn DatagramConn, isClient bool) *Mux {
	ctx, cancel := context.WithCancel(parent)
	m := &Mux{
		conn: conn, ctx: ctx, cancel: cancel,
		streams: make(map[uint32]*fecchan.Channel),
		isClient: isClient,
		acceptCh: make(chan *fecchan.Channel, 64),
	}
	if isClient {
		m.nextID = 1
	} else {
		m.nextID = 2
	}
	go m.rxLoop()
	return m
}

type streamConn struct {
	m  *Mux
	id uint32
}

func (s streamConn) SendDatagram(p []byte) error {
	buf := make([]byte, 4+len(p))
	binary.BigEndian.PutUint32(buf[0:4], s.id)
	copy(buf[4:], p)
	return s.m.conn.SendDatagram(buf)
}

func (s streamConn) ReceiveDatagram(ctx context.Context) ([]byte, error) {
	ch := s.m.getStream(s.id)
	if ch == nil {
		return nil, io.EOF
	}
	return ch.RawRecv(ctx)
}

func (m *Mux) getStream(id uint32) *fecchan.Channel {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.streams[id]
}

// Open 创建一条新的可靠流（客户端）。
func (m *Mux) Open() (*fecchan.Channel, error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errors.New("fecmux: closed")
	}
	id := m.nextID
	m.nextID += 2
	ch := fecchan.NewRaw(m.ctx, streamConn{m, id})
	m.streams[id] = ch
	m.mu.Unlock()
	ch.StartNack()
	return ch, nil
}

// Accept 等待对端新流（服务端）。
func (m *Mux) Accept(ctx context.Context) (*fecchan.Channel, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case ch, ok := <-m.acceptCh:
		if !ok {
			return nil, errors.New("fecmux: closed")
		}
		return ch, nil
	}
}

func (m *Mux) rxLoop() {
	for {
		pkt, err := m.conn.ReceiveDatagram(m.ctx)
		if err != nil {
			m.Close()
			return
		}
		if len(pkt) < 5 {
			continue
		}
		id := binary.BigEndian.Uint32(pkt[0:4])
		m.mu.Lock()
		ch, ok := m.streams[id]
		if !ok {
			// 对端发起的新流
			if m.closed {
				m.mu.Unlock()
				continue
			}
			ch = fecchan.NewRaw(m.ctx, streamConn{m, id})
			m.streams[id] = ch
			ch.StartNack()
			m.mu.Unlock()
			select {
			case m.acceptCh <- ch:
			default:
			}
		} else {
			m.mu.Unlock()
		}
		ch.RawFeed(pkt[4:])
	}
}

func (m *Mux) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	for _, ch := range m.streams {
		ch.Close()
	}
	m.mu.Unlock()
	close(m.acceptCh)
	m.cancel()
}

// OverQUIC 适配。
type quicAdapter struct{ c *quic.Conn }

func (a quicAdapter) SendDatagram(p []byte) error { return a.c.SendDatagram(p) }
func (a quicAdapter) ReceiveDatagram(ctx context.Context) ([]byte, error) {
	return a.c.ReceiveDatagram(ctx)
}

func NewOverQUIC(parent context.Context, c *quic.Conn, isClient bool) *Mux {
	return New(parent, quicAdapter{c}, isClient)
}