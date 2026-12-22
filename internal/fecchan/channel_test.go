package fecchan

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"math/big"
	mrand "math/rand"
	"sync"
	"testing"
	"time"
)

// lossyPipe 模拟双向 UDP：可配丢包率与乱序延迟。
type lossyPipe struct {
	a, b chan []byte
	loss float64
	r    *mrand.Rand
	mu   sync.Mutex
}

func newLossyPipe(loss float64) *lossyPipe {
	return &lossyPipe{a: make(chan []byte, 8192), b: make(chan []byte, 8192), loss: loss, r: mrand.New(mrand.NewSource(42))}
}

func (p *lossyPipe) send(ch chan []byte, pkt []byte) error {
	p.mu.Lock()
	drop := p.r.Float64() < p.loss
	p.mu.Unlock()
	if drop {
		return nil // 模拟丢包：静默丢弃
	}
	cp := append([]byte(nil), pkt...)
	// 模拟 15ms 单向延迟（真实网络 RTT 量级；即时管道会掩盖时序问题）
	time.AfterFunc(15*time.Millisecond, func() {
		select {
		case ch <- cp:
		default:
		}
	})
	return nil
}

type pipeEnd struct {
	p   *lossyPipe
	out chan []byte
	in  chan []byte
}

func (e pipeEnd) SendDatagram(pkt []byte) error { return e.p.send(e.out, pkt) }
func (e pipeEnd) ReceiveDatagram(ctx context.Context) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case pkt := <-e.in:
		return pkt, nil
	}
}

func endpoints(p *lossyPipe) (DatagramConn, DatagramConn) {
	return pipeEnd{p, p.a, p.b}, pipeEnd{p, p.b, p.a}
}

func runEcho(t *testing.T, loss float64, size int) {
	t.Helper()
	p := newLossyPipe(loss)
	ea, eb := endpoints(p)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	ca := New(ctx, ea)
	cb := New(ctx, eb)
	ca.StartNack()
	cb.StartNack()
	defer ca.Close()
	defer cb.Close()

	// b 端回显
	go func() { io.Copy(cb, cb) }()

	payload := make([]byte, size)
	rand.Read(payload)
	done := make(chan error, 1)
	go func() {
		_, err := ca.Write(payload)
		done <- err
	}()
	got := make([]byte, size)
	if _, err := io.ReadFull(ca, got); err != nil {
		t.Fatalf("loss=%.0f%% read: %v", loss*100, err)
	}
	if err := <-done; err != nil {
		t.Fatalf("write: %v", err)
	}
	if !bytes.Equal(payload, got) {
		t.Fatalf("loss=%.0f%% data mismatch", loss*100)
	}
}

func TestClean(t *testing.T)      { runEcho(t, 0.0, 256*1024) }
func TestLoss5(t *testing.T)      { runEcho(t, 0.05, 256*1024) }
func TestLoss20(t *testing.T)     { runEcho(t, 0.20, 256*1024) }
func TestLoss40(t *testing.T)     { runEcho(t, 0.40, 128*1024) }

func TestBigMessage(t *testing.T) {
	// 跨多块大消息 + 中等丢包
	n, _ := rand.Int(rand.Reader, big.NewInt(1000))
	_ = n
	runEcho(t, 0.10, 1024*1024)
}