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
	"log"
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
	frameLoss  byte = 6 // 入向丢包率反馈: permille(2,BE)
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
	nackCnt  uint64
	ackCnt   uint64
	rateMu   sync.Mutex
	rateBps  float64   // 当前发送速率 bytes/s（含冗余）
	tokens   float64
	lastFill time.Time
	rttEst   time.Duration // ACK 往返估计
	minRTT   time.Duration
	minRTTAt time.Time
	btlBw    float64 // 窗口最大交付速率
	btlBwAt  time.Time
	lastAckAt time.Time
	sendTime map[uint64]time.Time
	lastCut  time.Time
	lastNackUpto uint64
	lastNackAt   time.Time

	// 入向丢包统计（滑动 5s）
	lossMu    sync.Mutex
	lossSlots [5]struct{ sec int64; hi, got uint64 }
	peerLoss  float64 // 对端报告的入向丢包率（决定本端发送冗余）

	dec *fec.Decoder
	// 组内块头: blockID(8) + chunk。FEC 组粒度=单块（k=1 简化）或聚合。
	// v0.4 采用每块一个 FEC 组（k=1,m=2）：实现简单、修复及时；后续可聚合提效。
	blockEnc *fec.Encoder
	curM     int
	nackEnc  *fec.Encoder

	ackCond *sync.Cond
}

// NewRaw 创建由外部喂包的通道（fecmux 用）：不启动 rxLoop/keepalive。
func NewRaw(parent context.Context, conn DatagramConn) *Channel {
	c := newChannel(parent, conn)
	go c.statsLoop()
	go c.keepalive() // 丢包反馈/自适应冗余也需要在 Raw 模式运行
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
	case frameLoss:
		if len(pkt) >= 3 {
			c.rateMu.Lock()
			c.peerLoss = float64(binary.BigEndian.Uint16(pkt[1:3])) / 1000
			c.rateMu.Unlock()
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
	go c.statsLoop()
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
	c.rateBps = 4 * 1024 * 1024 // 起步 4MB/s（高 BDP 线路需大窗口），BBR 式带宽探测收敛
	c.tokens = 32 * 1024
	c.lastFill = time.Now()
	c.rttEst = 300 * time.Millisecond
	c.sendTime = make(map[uint64]time.Time)
	enc, _ := fec.NewEncoder(1, fecM)
	c.blockEnc = enc
	c.curM = fecM
	nenc, _ := fec.NewEncoder(1, 5) // NACK 重发高冗余
	c.nackEnc = nenc
	return c
}

func (c *Channel) statsLoop() {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	var lastAck, lastNack uint64
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-t.C:
			c.rateMu.Lock()
			rate, rtt := c.rateBps, c.rttEst
			c.rateMu.Unlock()
			c.sendMu.Lock()
			pending := len(c.sentBlocks)
			c.sendMu.Unlock()
			na, nn := c.ackCnt, c.nackCnt
			c.rateMu.Lock(); pl := c.peerLoss; bw := c.btlBw; c.rateMu.Unlock()
			c.sendMu.Lock(); m := c.curM; c.sendMu.Unlock()
			log.Printf("[fec] rate=%.0fKB/s bw=%.0fKB/s rtt=%v m=%d peerLoss=%.1f%% pending=%d ack/s=%.0f nack/s=%.0f",
				rate/1024, bw/1024, rtt, m, pl*100, pending, float64(na-lastAck)/2, float64(nn-lastNack)/2)
			lastAck, lastNack = na, nn
		}
	}
}

func (c *Channel) keepalive() {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	lt := time.NewTicker(1 * time.Second)
	defer lt.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-t.C:
			c.conn.SendDatagram([]byte{framePing})
		case <-lt.C:
			// 汇总近 5s 入向丢包率并反馈对端（2 份冗余）
			c.lossMu.Lock()
			now := time.Now().Unix()
			var hi, got uint64
			for _, sl := range c.lossSlots {
				if sl.sec >= now-4 {
					hi += sl.hi
					got += sl.got
				}
			}
			var permille uint16
			if hi > 20 {
				l := float64(hi-got) / float64(hi)
				if l < 0 { l = 0 }
				if l > 1 { l = 1 }
				permille = uint16(l * 1000)
			}
			c.lossMu.Unlock()
			f := make([]byte, 3)
			f[0] = frameLoss
			binary.BigEndian.PutUint16(f[1:3], permille)
			c.conn.SendDatagram(f)
			c.conn.SendDatagram(f)
			// 按对端报告的丢包率自适应本端发送冗余（tsubasa 思路）
			c.rateMu.Lock()
			pl := c.peerLoss
			c.rateMu.Unlock()
			c.setRedundancy(pl)
		}
	}
}

// setRedundancy 按丢包率选每块修复分片数：0%→1+0(零开销)，低→1+1，高→1+3
func (c *Channel) setRedundancy(loss float64) {
	var m int
	switch {
	case loss < 0.005:
		m = 0
	case loss < 0.05:
		m = 1
	case loss < 0.15:
		m = 2
	default:
		m = 3
	}
	c.sendMu.Lock()
	if c.curM != m {
		enc, err := fec.NewEncoder(1, m)
		if err == nil {
			c.blockEnc = enc
			c.curM = m
		}
	}
	c.sendMu.Unlock()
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
		case frameLoss:
			if len(pkt) >= 3 {
				c.rateMu.Lock()
				c.peerLoss = float64(binary.BigEndian.Uint16(pkt[1:3])) / 1000
				c.rateMu.Unlock()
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
	c.lossMu.Lock()
	sec := time.Now().Unix()
	sl := &c.lossSlots[sec%5]
	if sl.sec != sec {
		*sl = struct{ sec int64; hi, got uint64 }{sec: sec}
	}
	sl.got++
	if id+1 > sl.hi {
		sl.hi = id + 1
	}
	c.lossMu.Unlock()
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
		c.ackCnt += uint64(acked)
		c.rateMu.Lock()
		now := time.Now()
		// RTT 样本 + 窗口最小值（MinRTT，10s 窗口）
		if st, ok := c.sendTime[upto-1]; ok {
			rtt := time.Since(st)
			if rtt > time.Millisecond && rtt < 5*time.Second {
				c.rttEst = (c.rttEst*7 + rtt) / 8
				if c.minRTT == 0 || rtt < c.minRTT || now.Sub(c.minRTTAt) > 10*time.Second {
					c.minRTT, c.minRTTAt = rtt, now
				}
			}
			delete(c.sendTime, upto-1)
		}
		// 交付速率样本（BBR 式）：本次确认字节 / 距上次 ACK 间隔
		if !c.lastAckAt.IsZero() {
			dt := now.Sub(c.lastAckAt).Seconds()
			if dt > 0.001 {
				rate := float64(acked) * 2100 / dt // 线上字节（1+1 冗余 ~2x1050）
				if rate > c.btlBw || now.Sub(c.btlBwAt) > 3*time.Second {
					c.btlBw, c.btlBwAt = rate, now
				}
			}
		}
		c.lastAckAt = now
		// 目标速率 = 实测带宽 × 1.25（BBR probe 增益）
		target := c.btlBw * 1.25
		if target < 500*1024 {
			target = 500 * 1024 // 保底
		}
		// 拥塞信号 = RTT 膨胀（不是丢包！）：超过 MinRTT 1.5 倍说明队列在涨
		if c.minRTT > 0 && c.rttEst > c.minRTT*3/2 {
			target = c.rateBps * 0.9 // 温和收
		}
		// 平滑逼近目标（每 ACK 最多涨 10%，防突发压垮）
		if target > c.rateBps {
			c.rateBps += (target - c.rateBps) * 0.1
			if c.rateBps < target*0.5 {
				c.rateBps = target * 0.5
			}
		} else {
			c.rateBps = target
		}
		if c.rateBps > 25*1024*1024 {
			c.rateBps = 25 * 1024 * 1024
		}
		c.rateMu.Unlock()
	}
}

func (c *Channel) onNack(upto uint64) {
	c.nackCnt++
	// tsubasa 原则：丢包不是拥塞信号（FEC 负责修复），绝不因 NACK 降速。
	// 拥塞信号只看 RTT 膨胀（见 onAck）。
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