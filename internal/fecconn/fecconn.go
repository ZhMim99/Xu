// Package fecconn 在 UDP 与 QUIC 之间加一层前向纠错。
// 数据包立即发出；每组（最多 K 个，或超过 FlushAfter）之后补发 RS 修复包。
// 可靠性、重传、多路复用仍全部由 QUIC 负责。
// 注意：本层不认证、不加密，机密性与完整性由内层 QUIC 保证。
package fecconn

import (
	"encoding/binary"
	"math"
	"math/rand/v2"
	"net"
	"sync"
	"time"

	"github.com/klauspost/reedsolomon"
)

const (
	K          = 10
	maxM       = 20
	FlushAfter = 5 * time.Millisecond  // 凑不满一组时的最长等待
	holdFor    = 30 * time.Millisecond // 等待修复、保持顺序的最长时间
	reportGap  = 500 * time.Millisecond

	tData, tParity, tReport = 1, 2, 3
	// type(1) wire(4) group(4) idx(1) k(1) m(1) dseq(4)
	hdr = 16
	// Overhead 是相对内层包的最大额外字节（修复包含 2 字节长度前缀）。
	Overhead = hdr + 2
)

type group struct {
	shards [][]byte // 长度 K+maxM；数据分片带 2 字节长度前缀
	seen   [K]bool  // 已交给上层排序队列
	base   uint32   // 组内第 0 个数据包的 dseq
	k, m   int      // 收到修复包后才知道
}

type peer struct {
	addr net.Addr
	// 发送侧
	wire, gid, dseq uint32
	cur             [][]byte
	curBase         uint32
	timer           *time.Timer
	loss            float64 // 对端报告的本端发送方向丢包率
	// 接收侧
	groups     map[uint32]*group
	order      []uint32
	started    bool
	next       uint32
	held       map[uint32][]byte
	gapTimer   *time.Timer
	rxMax      uint32
	rxBase     uint32
	rxCount    int
	lastReport time.Time
	rxLoss     float64
}

type packet struct {
	b    []byte
	addr net.Addr
}

// Conn 实现 net.PacketConn。
type Conn struct {
	net.PacketConn
	mu    sync.Mutex
	peers map[string]*peer
	out   chan packet
	done  chan struct{}
	once  sync.Once
	rerr  error

	dmu      sync.Mutex
	deadline time.Time
	dchange  chan struct{}
}

// Wrap 包装一个 UDP socket。两端必须同时启用。
func Wrap(pc net.PacketConn) *Conn {
	return wrap(pc, nil)
}

// DemuxPacket 是统一 UDP 分发器交给 FEC 层的已接收包。
type DemuxPacket struct {
	B    []byte
	Addr net.Addr
}

// NewDemux 创建由外部统一读取 socket 的 FEC PacketConn。
// 数据按原始 net.Addr 隔离，普通 QUIC 不进入此队列。
func NewDemux(pc net.PacketConn, demux <-chan DemuxPacket) *Conn {
	c := &Conn{PacketConn: pc, peers: map[string]*peer{}, out: make(chan packet, 4096),
		done: make(chan struct{}), dchange: make(chan struct{})}
	go c.demuxLoop(demux)
	return c
}

// HeaderLen 返回 FEC 头长，供同端口协议识别。
func HeaderLen() int { return hdr }

// ValidType 判断首字节是否为 FEC 线格式。QUIC 首字节不会取 1/2/3。
func ValidType(b byte) bool { return b >= tData && b <= tReport }

// wrap 的 demux 非空时，由 ListenAuto 统一读取 socket 并分发；
// 否则自己读取 socket。同一 peer 的普通 QUIC 与 FEC 状态完全隔离。
func wrap(pc net.PacketConn, demux <-chan DemuxPacket) *Conn {
	c := &Conn{PacketConn: pc, peers: map[string]*peer{}, out: make(chan packet, 4096),
		done: make(chan struct{}), dchange: make(chan struct{})}
	if demux == nil {
		go c.readLoop()
	} else {
		go c.demuxLoop(demux)
	}
	return c
}

func (c *Conn) demuxLoop(ch <-chan DemuxPacket) {
	for p := range ch {
		c.mu.Lock()
		c.handle(c.peer(p.Addr), p.B)
		c.mu.Unlock()
	}
}

func (c *Conn) peer(a net.Addr) *peer {
	p := c.peers[a.String()]
	if p == nil {
		if len(c.peers) >= 1024 { // 防止伪造源地址撑爆内存
			for key := range c.peers {
				delete(c.peers, key)
				break
			}
		}
		p = &peer{addr: a, gid: rand.Uint32(), groups: map[uint32]*group{}, held: map[uint32][]byte{}, lastReport: time.Now()}
		c.peers[a.String()] = p
	}
	return p
}

// parityFor 返回让“整组修不回”的概率低于 0.5% 所需的最少修复包数。
func parityFor(n int, loss float64) int {
	if loss < 0.002 {
		return 0
	}
	loss = math.Min(loss, 0.5)
	for m := 1; m < maxM; m++ {
		t := n + m
		term := math.Pow(1-loss, float64(t)) // P(丢 0 个)
		cdf := term
		for i := 1; i <= m; i++ {
			term *= float64(t-i+1) / float64(i) * loss / (1 - loss)
			cdf += term
		}
		if 1-cdf < 0.005 {
			return m
		}
	}
	return maxM
}

func (c *Conn) send(p *peer, typ byte, gid uint32, idx, k, m int, dseq uint32, body []byte) error {
	b := make([]byte, hdr+len(body))
	b[0] = typ
	binary.BigEndian.PutUint32(b[1:], p.wire)
	binary.BigEndian.PutUint32(b[5:], gid)
	b[9], b[10], b[11] = byte(idx), byte(k), byte(m)
	binary.BigEndian.PutUint32(b[12:], dseq)
	copy(b[hdr:], body)
	p.wire++
	_, err := c.PacketConn.WriteTo(b, p.addr)
	return err
}

func (c *Conn) WriteTo(b []byte, a net.Addr) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.peer(a)
	s := make([]byte, 2+len(b))
	binary.BigEndian.PutUint16(s, uint16(len(b)))
	copy(s[2:], b)
	if len(p.cur) == 0 {
		p.curBase = p.dseq
		gid := p.gid
		p.timer = time.AfterFunc(FlushAfter, func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			if p.gid == gid {
				c.flush(p)
			}
		})
	}
	err := c.send(p, tData, p.gid, len(p.cur), 0, 0, p.dseq, b)
	p.dseq++
	p.cur = append(p.cur, s)
	if len(p.cur) == K {
		c.flush(p)
	}
	return len(b), err
}

// flush 发送当前组的修复包。调用方持有 c.mu。
func (c *Conn) flush(p *peer) {
	k := len(p.cur)
	if k == 0 {
		return
	}
	p.timer.Stop()
	if m := parityFor(k, p.loss); m > 0 {
		size := 0
		for _, s := range p.cur {
			size = max(size, len(s))
		}
		shards := make([][]byte, k+m)
		for i := range shards {
			shards[i] = make([]byte, size)
			if i < k {
				copy(shards[i], p.cur[i])
			}
		}
		if rs, err := reedsolomon.New(k, m); err == nil && rs.Encode(shards) == nil {
			for i := k; i < k+m; i++ {
				c.send(p, tParity, p.gid, i, k, m, p.curBase, shards[i])
			}
		}
	}
	p.cur = nil
	p.gid++
}

func (c *Conn) readLoop() {
	buf := make([]byte, 65536)
	for {
		n, a, err := c.PacketConn.ReadFrom(buf)
		if err != nil {
			c.rerr = err
			c.once.Do(func() { close(c.done) })
			return
		}
		if n >= hdr && buf[0] >= tData && buf[0] <= tReport {
			c.mu.Lock()
			c.handle(c.peer(a), append([]byte(nil), buf[:n]...))
			c.mu.Unlock()
		}
	}
}

func (c *Conn) handle(p *peer, b []byte) {
	typ := b[0]
	wire := binary.BigEndian.Uint32(b[1:])
	gid := binary.BigEndian.Uint32(b[5:])
	idx, k, m := int(b[9]), int(b[10]), int(b[11])
	dseq := binary.BigEndian.Uint32(b[12:])
	body := b[hdr:]
	c.measure(p, wire)
	if typ == tReport {
		if len(body) == 2 {
			p.loss = float64(binary.BigEndian.Uint16(body)) / 1000
		}
		return
	}
	if (typ == tReport && (idx != 0 || k != 0 || m != 0 || dseq != 0)) ||
		(typ == tData && (idx >= K || k != 0 || m != 0)) ||
		(typ == tParity && (k < 1 || k > K || m < 1 || m > maxM || idx < k || idx >= k+m)) {
		return
	}
	g := p.groups[gid]
	if g == nil {
		if len(p.order) >= 512 {
			delete(p.groups, p.order[0])
			p.order = p.order[1:]
		}
		g = &group{shards: make([][]byte, K+maxM)}
		p.groups[gid] = g
		p.order = append(p.order, gid)
	}
	if typ == tData {
		g.base = dseq - uint32(idx)
		if g.shards[idx] == nil {
			s := make([]byte, 2+len(body))
			binary.BigEndian.PutUint16(s, uint16(len(body)))
			copy(s[2:], body)
			g.shards[idx] = s
		}
		if !g.seen[idx] {
			g.seen[idx] = true
			c.enqueue(p, dseq, body)
		}
	} else {
		g.base, g.k, g.m = dseq, k, m
		g.shards[idx] = body
	}
	c.recover(p, g)
}

func (c *Conn) recover(p *peer, g *group) {
	if g.k == 0 {
		return
	}
	have, missing, size := 0, false, 0
	for i := 0; i < g.k+g.m; i++ {
		if g.shards[i] != nil {
			have++
			if i >= g.k {
				size = len(g.shards[i])
			}
		} else if i < g.k && !g.seen[i] {
			missing = true
		}
	}
	if !missing || have < g.k || size == 0 {
		return
	}
	shards := make([][]byte, g.k+g.m)
	for i := range shards {
		if s := g.shards[i]; s != nil {
			if len(s) > size {
				return
			}
			shards[i] = make([]byte, size)
			copy(shards[i], s)
		}
	}
	rs, err := reedsolomon.New(g.k, g.m)
	if err != nil || rs.ReconstructData(shards) != nil {
		return
	}
	for i := 0; i < g.k; i++ {
		if g.seen[i] || len(shards[i]) < 2 {
			continue
		}
		n := int(binary.BigEndian.Uint16(shards[i]))
		if n <= len(shards[i])-2 {
			g.seen[i] = true
			c.enqueue(p, g.base+uint32(i), shards[i][2:2+n])
		}
	}
}

// enqueue 按 dseq 顺序交付，避免 QUIC 把“修复得晚”误判为丢包。
func (c *Conn) enqueue(p *peer, dseq uint32, b []byte) {
	if !p.started {
		// 首包之前可能还有丢失的包，起点取 0（发送端 dseq 从 0 开始）
		p.started = true
		if dseq > K {
			p.next = dseq
		}
	}
	d := int32(dseq - p.next)
	if d < 0 { // 已经放弃等待的迟到包，直接交付
		c.deliver(p, b)
		return
	}
	if d > 4096 { // 对端重启或长时间中断
		p.held = map[uint32][]byte{}
		p.next = dseq
	}
	p.held[dseq] = b
	c.drain(p)
}

func (c *Conn) drain(p *peer) {
	for {
		b, ok := p.held[p.next]
		if !ok {
			break
		}
		delete(p.held, p.next)
		p.next++
		c.deliver(p, b)
		if p.gapTimer != nil {
			p.gapTimer.Stop()
			p.gapTimer = nil
		}
	}
	if len(p.held) > 0 && p.gapTimer == nil {
		var t *time.Timer
		t = time.AfterFunc(holdFor, func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			if p.gapTimer != t || len(p.held) == 0 {
				return
			}
			p.gapTimer = nil
			best := int32(math.MaxInt32)
			for s := range p.held { // 跳到最早的已到达包
				best = min(best, int32(s-p.next))
			}
			p.next += uint32(best)
			c.drain(p)
		})
		p.gapTimer = t
	}
}

func (c *Conn) deliver(p *peer, b []byte) {
	select {
	case c.out <- packet{b, p.addr}:
	default: // 队列满等同丢包，交给 QUIC 处理
	}
}

// measure 按线上包序号统计丢包率（修复之前的真实丢包），并回报对端。
func (c *Conn) measure(p *peer, wire uint32) {
	if d := int32(wire - p.rxMax); d > 0 {
		p.rxMax = wire
	}
	p.rxCount++
	total := int32(p.rxMax - p.rxBase + 1)
	if time.Since(p.lastReport) < reportGap || total < 50 {
		return
	}
	l := math.Max(0, 1-float64(p.rxCount)/float64(total))
	if total > 100000 {
		l = 0
	}
	// 上升快、下降慢
	if l > p.rxLoss {
		p.rxLoss = l
	} else {
		p.rxLoss = p.rxLoss*0.8 + l*0.2
	}
	p.rxBase, p.rxCount, p.lastReport = p.rxMax+1, 0, time.Now()
	var r [2]byte
	binary.BigEndian.PutUint16(r[:], uint16(p.rxLoss*1000))
	c.send(p, tReport, 0, 0, 0, 0, 0, r[:])
	c.send(p, tReport, 0, 0, 0, 0, 0, r[:])
}

type timeout struct{}

func (timeout) Error() string   { return "i/o timeout" }
func (timeout) Timeout() bool   { return true }
func (timeout) Temporary() bool { return true }

func (c *Conn) ReadFrom(b []byte) (int, net.Addr, error) {
	for {
		c.dmu.Lock()
		dl, change := c.deadline, c.dchange
		c.dmu.Unlock()
		var expired <-chan time.Time
		if !dl.IsZero() {
			expired = time.After(time.Until(dl))
		}
		select {
		case p := <-c.out:
			return copy(b, p.b), p.addr, nil
		case <-c.done:
			return 0, nil, c.rerr
		case <-expired:
			return 0, nil, timeout{}
		case <-change:
		}
	}
}

func (c *Conn) SetReadDeadline(t time.Time) error {
	c.dmu.Lock()
	defer c.dmu.Unlock()
	c.deadline = t
	close(c.dchange)
	c.dchange = make(chan struct{})
	return nil
}

func (c *Conn) SetDeadline(t time.Time) error {
	c.SetReadDeadline(t)
	return c.PacketConn.SetWriteDeadline(t)
}

func (c *Conn) SetReadBuffer(n int) error {
	if u, ok := c.PacketConn.(*net.UDPConn); ok {
		return u.SetReadBuffer(n)
	}
	return nil
}

func (c *Conn) SetWriteBuffer(n int) error {
	if u, ok := c.PacketConn.(*net.UDPConn); ok {
		return u.SetWriteBuffer(n)
	}
	return nil
}
