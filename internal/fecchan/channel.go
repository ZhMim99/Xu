// Package fecchan 在 QUIC DATAGRAM 上实现"分组 FEC + 选择性重传"的可靠有序通道。
// 每个应用层消息切成 ≤1100B 的块，块按 FEC 组编码发送；接收端凑齐即重建，
// 修不回的块发 NACK 请求单块重传（重传也走 FEC 组）。乱序块缓存重排后交付。
// 与 QUIC stream 不同：丢包不触发拥塞降速循环，靠冗余+精准重传兜底。
package fecchan

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sort"
	"sync"
	"time"

	"github.com/sagernet/quic-go"

	"xu/internal/fec"
)

// 帧类型（datagram 首字节）
const (
	frameData  byte = 1 // FEC 分片（内含块头）
	frameAck   byte = 2 // 累计确认: lastInOrder blockID(8)
	frameNack  byte = 3 // 请求重传: blockID(8)
	frameFin   byte = 4 // 流结束: 总块数(8)
	framePing  byte = 5 // 保活
)

const (
	blockPayload = 1000 // 每块应用数据字节
	fecK         = 4    // 数据分片
	fecM         = 1    // 修复分片（1+1；50% 开销，重丢包靠 NACK 1+5 补）
	maxBlockBuf  = 16384 // 接收乱序缓存块数
)

// DatagramConn 抽象 QUIC 连接的 datagram 能力（便于测试注入丢包）。
type DatagramConn interface {
	SendDatagram([]byte) error
	ReceiveDatagram(context.Context) ([]byte, error)
}

// Channel 是一条可靠有序的双向字节流（io.ReadWriteCloser）。
type Channel struct {
	conn DatagramConn
	ctx  context.Context
	cancel context.CancelFunc

	sendMu   sync.Mutex
	nextBlock uint64
	sentBlocks map[uint64][]byte // 保留待 ACK

	recvMu    sync.Mutex
	blocks    map[uint64][]byte
	nextRecv  uint64
	finBlock  uint64 // 0=未知
	readBuf   []byte
	readCond  *sync.Cond
	closed    bool
	err       error

	// pacing: 令牌桶限速（FEC 绕过 QUIC CC，必须自限速防压垮线路）
	rateMu   sync.Mutex
	rateBps  float64   // 当前发送速率 bytes/s（含冗余）
	tokens   float64
	lastFill time.Time
	rttEst   time.Duration // ACK 往返估计
	sendTime map[uint64]time.Time
	lastCut  time.Time
	lastNackUpto uint64
	lastNackAt   time.Time

	dec *fec.Decoder
	// 组内块头: blockID(8) + chunk。FEC 组粒度=单块（k=1 简化）或聚合。
	// v0.4 采用每块一个 FEC 组（k=1,m=2）：实现简单、修复及时；后续可聚合提效。
	blockEnc *fec.Encoder
	nackEnc  *fec.Encoder

	ackCond *sync.Cond
}

// NewRaw 创建由外部喂包的通道（fecmux 用）：不启动 rxLoop/keepalive。
func NewRaw(parent context.Context, conn DatagramConn) *Channel {
	c := newChannel(parent, conn)
	return c
}

// RawFeed 输入一个 fecchan 帧（mux 解复用后调用）。
func (c *Channel) RawFeed(pkt []byte) {
	if len(pkt) < 1 {
		return
	}
	switch pkt[0] {
	case frameData:
		c.onData(pkt[1:])
	case frameAck:
		if len(pkt) >= 9 {
			c.onAck(binary.BigEndian.Uint64(pkt[1:9]))
		}
	case frameNack:
		if len(pkt) >= 9 {
			c.onNack(binary.BigEndian.Uint64(pkt[1:9]))
		}
	case frameFin:
		if len(pkt) >= 9 {
			c.recvMu.Lock()
			c.finBlock = binary.BigEndian.Uint64(pkt[1:9])
			c.recvMu.Unlock()
			c.readCond.Broadcast()
		}
	}
}

// rawRecvQ 供 mux 的 streamConn.ReceiveDatagram（Raw 模式不使用，占位）。
func (c *Channel) RawRecv(ctx context.Context) ([]byte, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// New 创建通道并开始后台收包。
func New(parent context.Context, conn DatagramConn) *Channel {
	c := newChannel(parent, conn)
	go c.rxLoop()
	go c.keepalive()
	return c
}

func newChannel(parent context.Context, conn DatagramConn) *Channel {
	ctx, cancel := context.WithCancel(parent)
	c := &Channel{
		conn: conn, ctx: ctx, cancel: cancel,
		sentBlocks: make(map[uint64][]byte),
		blocks: make(map[uint64][]byte),
		dec: fec.NewDecoder(),
	}
	c.readCond = sync.NewCond(&c.recvMu)
	c.ackCond = sync.NewCond(&c.sendMu)
	c.rateBps = 2 * 1024 * 1024 // 起步 2MB/s 线上速率，按 ACK/NACK 自适应
	c.tokens = 32 * 1024
	c.lastFill = time.Now()
	c.rttEst = 300 * time.Millisecond
	c.sendTime = make(map[uint64]time.Time)
	enc, _ := fec.NewEncoder(1, fecM)
	c.blockEnc = enc
	nenc, _ := fec.NewEncoder(1, 5) // NACK 重发高冗余
	c.nackEnc = nenc
	return c
}

func (c *Channel) keepalive() {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-t.C:
			c.conn.SendDatagram([]byte{framePing})
		}
	}
}

// Write 切块发送（每块独立 FEC 组）。
func (c *Channel) Write(p []byte) (int, error) {
	total := 0
	for len(p) > 0 {
		c.sendMu.Lock()
		if c.closed {
			c.sendMu.Unlock()
			return total, io.ErrClosedPipe
		}
		// 滑窗:未确认块过多时等待 ACK(Cond 释放 sendMu,onAck 可进入)
		for len(c.sentBlocks) > 512 && !c.closed {
			c.ackCond.Wait()
		}
		if c.closed {
			c.sendMu.Unlock()
			return total, io.ErrClosedPipe
		}
		n := len(p)
		if n > blockPayload {
			n = blockPayload
		}
		id := c.nextBlock
		chunk := make([]byte, 8+n)
		binary.BigEndian.PutUint64(chunk[0:8], id)
		copy(chunk[8:], p[:n])
		c.sentBlocks[id] = chunk
		c.nextBlock++
		c.sendMu.Unlock() // pace/网络发送在锁外,避免与 onAck 死锁
		if err := c.sendBlock(id, chunk); err != nil {
			return total, err
		}
		total += n
		p = p[n:]
	}
	return total, nil
}

func (c *Channel) sendBlock(id uint64, chunk []byte) error {
	return c.sendBlockWith(c.blockEnc, id, chunk)
}

func (c *Channel) pace(n int) error {
	for {
		c.rateMu.Lock()
		now := time.Now()
		c.tokens += c.rateBps * now.Sub(c.lastFill).Seconds()
		c.lastFill = now
		if c.tokens > c.rateBps*0.2 { // 桶上限 200ms 突发
			c.tokens = c.rateBps * 0.2
		}
		if c.tokens >= float64(n) {
			c.tokens -= float64(n)
			c.rateMu.Unlock()
			return nil
		}
		need := float64(n) - c.tokens
		wait := time.Duration(need / c.rateBps * float64(time.Second))
		c.rateMu.Unlock()
		if wait < time.Millisecond {
			wait = time.Millisecond
		}
		if wait > 100*time.Millisecond {
			wait = 100 * time.Millisecond
		}
		select {
		case <-c.ctx.Done():
			return c.ctx.Err()
		case <-time.After(wait):
		}
	}
}

func (c *Channel) sendBlockWith(enc *fec.Encoder, id uint64, chunk []byte) error {
	shards, err := enc.Encode(chunk)
	if err != nil {
		return err
	}
	c.rateMu.Lock()
	c.sendTime[id] = time.Now()
	c.rateMu.Unlock()
	for _, s := range shards {
		frame := make([]byte, 1+len(s))
		frame[0] = frameData
		copy(frame[1:], s)
		if err := c.pace(len(frame)); err != nil {
			return err
		}
		if err := c.conn.SendDatagram(frame); err != nil {
			return err
		}
	}
	return nil
}

func (c *Channel) rxLoop() {
	for {
		pkt, err := c.conn.ReceiveDatagram(c.ctx)
		if err != nil {
			c.fail(err)
			return
		}
		if len(pkt) < 1 {
			continue
		}
		switch pkt[0] {
		case frameData:
			c.onData(pkt[1:])
		case frameAck:
			if len(pkt) >= 9 {
				c.onAck(binary.BigEndian.Uint64(pkt[1:9]))
			}
		case frameNack:
			if len(pkt) >= 9 {
				c.onNack(binary.BigEndian.Uint64(pkt[1:9]))
			}
		case frameFin:
			if len(pkt) >= 9 {
				c.recvMu.Lock()
				c.finBlock = binary.BigEndian.Uint64(pkt[1:9])
				c.recvMu.Unlock()
				c.readCond.Broadcast()
			}
		case framePing:
			// 保活无需处理
		}
	}
}

func (c *Channel) onData(shard []byte) {
	_, data, err := c.dec.Feed(shard)
	if err != nil || len(data) < 9 {
		return // 需要更多分片
	}
	id := binary.BigEndian.Uint64(data[0:8])
	c.recvMu.Lock()
	if _, dup := c.blocks[id]; !dup && id >= c.nextRecv && len(c.blocks) < maxBlockBuf {
		c.blocks[id] = data[8:]
	}
	// 推进连续序列并回 ACK
	for {
		b, ok := c.blocks[c.nextRecv]
		if !ok {
			break
		}
		c.readBuf = append(c.readBuf, b...)
		delete(c.blocks, c.nextRecv)
		c.nextRecv++
	}
	ackAt := c.nextRecv
	c.readCond.Broadcast()
	c.recvMu.Unlock()
	ack := make([]byte, 9)
	ack[0] = frameAck
	binary.BigEndian.PutUint64(ack[1:9], ackAt)
	// ACK 冗余 2 份:丢失会卡死发送窗口
	c.conn.SendDatagram(ack)
	c.conn.SendDatagram(ack)
}

func (c *Channel) onAck(upto uint64) {
	c.sendMu.Lock()
	acked := 0
	for id := range c.sentBlocks {
		if id < upto {
			delete(c.sentBlocks, id)
			acked++
		}
	}
	c.rateMu.Lock()
	for id := range c.sendTime {
		if id < upto {
			delete(c.sendTime, id)
		}
	}
	c.rateMu.Unlock()
	c.ackCond.Broadcast()
	c.sendMu.Unlock()
	if acked > 0 {
		c.rateMu.Lock()
		// RTT 估计（最早未确认块的发送时间）
		if st, ok := c.sendTime[upto-1]; ok {
			rtt := time.Since(st)
			if rtt > 20*time.Millisecond && rtt < 5*time.Second {
				c.rttEst = (c.rttEst*7 + rtt) / 8
			}
			delete(c.sendTime, upto-1)
		}
		// 加性增：每 ACK 提升 ~1 块/RTT 的速率
		c.rateBps += float64(acked*1200) / c.rttEst.Seconds() // 每 RTT 涨 ~1 MTU 线上速率
		if c.rateBps > 12*1024*1024 { // 上限 12MB/s（含冗余）
			c.rateBps = 12 * 1024 * 1024
		}
		c.rateMu.Unlock()
	}
}

func (c *Channel) onNack(upto uint64) {
	// 丢包信号：速率 ×0.85（每 200ms 最多降一次，防 NACK 连环降速）
	c.rateMu.Lock()
	if time.Since(c.lastCut) > 200*time.Millisecond {
		c.rateBps *= 0.85
		if c.rateBps < 500*1024 {
			c.rateBps = 500 * 1024
		}
		c.lastCut = time.Now()
	}
	c.rateMu.Unlock()
	// NACK 语义 = 接收端连续序列卡点：重发从卡点起的全部未确认块
	//（单块 NACK 在突发丢包下逐个请求太慢，批量重发配合 FEC 冗余快速补齐）
	// 去抖:同一卡点 300ms 内只重发一次(等修复分片到达)
	c.rateMu.Lock()
	if upto == c.lastNackUpto && time.Since(c.lastNackAt) < 300*time.Millisecond {
		c.rateMu.Unlock()
		return
	}
	c.lastNackUpto, c.lastNackAt = upto, time.Now()
	c.rateMu.Unlock()
	c.sendMu.Lock()
	var ids []uint64
	for id := range c.sentBlocks {
		if id >= upto {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	if len(ids) > 16 {
		ids = ids[:16] // 每轮最多 16 块,优先缺口附近,防重发风暴饿死新数据
	}
	chunks := make([][]byte, len(ids))
	for i, id := range ids {
		chunks[i] = c.sentBlocks[id]
	}
	c.sendMu.Unlock() // 锁外 pace+发送
	for i, id := range ids {
		c.sendBlockWith(c.nackEnc, id, chunks[i])
	}
}

// Read 阻塞读有序数据。
func (c *Channel) Read(p []byte) (int, error) {
	c.recvMu.Lock()
	defer c.recvMu.Unlock()
	for len(c.readBuf) == 0 {
		if c.err != nil {
			return 0, c.err
		}
		if c.finBlock != 0 && c.nextRecv >= c.finBlock {
			return 0, io.EOF
		}
		if c.closed {
			return 0, io.ErrClosedPipe
		}
		c.readCond.Wait()
	}
	n := copy(p, c.readBuf)
	c.readBuf = c.readBuf[n:]
	return n, nil
}

// CloseWrite 发送 FIN（半关闭：对端读到 EOF）。
func (c *Channel) CloseWrite() error {
	c.sendMu.Lock()
	n := c.nextBlock
	c.sendMu.Unlock()
	f := make([]byte, 9)
	f[0] = frameFin
	binary.BigEndian.PutUint64(f[1:9], n)
	return c.conn.SendDatagram(f)
}

func (c *Channel) Close() error {
	c.CloseWrite()
	c.fail(io.ErrClosedPipe)
	c.cancel()
	return nil
}

func (c *Channel) fail(err error) {
	c.recvMu.Lock()
	if c.err == nil {
		c.err = err
	}
	c.closed = true
	c.recvMu.Unlock()
	c.readCond.Broadcast()
	c.sendMu.Lock()
	c.ackCond.Broadcast()
	c.sendMu.Unlock()
}

// nackLoop 由上层启动：周期扫描缺口请求重传。
func (c *Channel) StartNack() {
	go func() {
		t := time.NewTicker(80 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-c.ctx.Done():
				return
			case <-t.C:
				c.recvMu.Lock()
				// 找 nextRecv 缺口（已有更高块到达说明中间丢了）
				var gap uint64 = 0
				for id := range c.blocks {
					if id > c.nextRecv {
						gap = c.nextRecv
						break
					}
				}
				c.recvMu.Unlock()
				if gap > 0 || c.hasGap() {
					f := make([]byte, 9)
					f[0] = frameNack
					binary.BigEndian.PutUint64(f[1:9], c.nextRecvGap())
					// NACK 冗余 3 份:40% 丢包下单份丢失率 40%,3 份全丢仅 6.4%
					for i := 0; i < 3; i++ {
						c.conn.SendDatagram(f)
					}
				}
			}
		}
	}()
}

func (c *Channel) hasGap() bool {
	c.recvMu.Lock()
	defer c.recvMu.Unlock()
	for id := range c.blocks {
		if id > c.nextRecv {
			return true
		}
	}
	return false
}

func (c *Channel) nextRecvGap() uint64 {
	c.recvMu.Lock()
	defer c.recvMu.Unlock()
	return c.nextRecv
}

var _ io.ReadWriteCloser = (*Channel)(nil)

// WrapQUIC 适配 *quic.Conn。
type quicAdapter struct{ c *quic.Conn }

func (a quicAdapter) SendDatagram(p []byte) error { return a.c.SendDatagram(p) }
func (a quicAdapter) ReceiveDatagram(ctx context.Context) ([]byte, error) {
	return a.c.ReceiveDatagram(ctx)
}

func NewOverQUIC(parent context.Context, c *quic.Conn) *Channel {
	ch := New(parent, quicAdapter{c})
	ch.StartNack()
	return ch
}

var ErrClosed = errors.New("fecchan: closed")
var _ = fmt.Sprintf // keep fmt for future debug