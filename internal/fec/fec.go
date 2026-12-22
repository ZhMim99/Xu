// Package fec 实现 xu 的前向纠错编解码层（clean-room 实现）。
// 思路：数据分片按组编码，附带修复分片；接收端丢包时直接用修复分片
// 重建原始数据，避免"丢包→重传→降速"循环。RS 码基于 klauspost/reedsolomon。
package fec

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/klauspost/reedsolomon"
)

// ShardHeader 线格式（每个分片前 8 字节）:
// groupID(4,BE) shardIdx(1) dataShards(1) parityShards(1) payloadLen(1 保留=0)
// 实际: groupID(4) idx(1) k(1) m(1) origLen(2,BE 仅 idx=0 有效，组内原始总长)
const HeaderLen = 9

type Encoder struct {
	k, m int // 数据分片数 / 修复分片数
	rs   reedsolomon.Encoder
	gid  uint32
}

func NewEncoder(k, m int) (*Encoder, error) {
	if k < 1 || m < 0 || k+m > 255 {
		return nil, fmt.Errorf("fec: invalid k=%d m=%d", k, m)
	}
	rs, err := reedsolomon.New(k, m)
	if err != nil {
		return nil, err
	}
	return &Encoder{k: k, m: m, rs: rs}, nil
}

// Encode 将 data 编为一组带线头的分片（k 个数据 + m 个修复）。
// 返回的每个分片可直接作为 QUIC datagram 载荷发送。
func (e *Encoder) Encode(data []byte) ([][]byte, error) {
	if len(data) == 0 || len(data) > 65535 {
		return nil, fmt.Errorf("fec: invalid data len %d", len(data))
	}
	shards, err := e.rs.Split(data)
	if err != nil {
		return nil, err
	}
	if e.m > 0 {
		if err := e.rs.Encode(shards); err != nil {
			return nil, err
		}
	}
	e.gid++
	out := make([][]byte, e.k+e.m)
	for i, s := range shards {
		buf := make([]byte, HeaderLen+len(s))
		binary.BigEndian.PutUint32(buf[0:4], e.gid)
		buf[4] = byte(i)
		buf[5] = byte(e.k)
		buf[6] = byte(e.m)
		binary.BigEndian.PutUint16(buf[7:9], uint16(len(data)))
		copy(buf[HeaderLen:], s)
		out[i] = buf
	}
	return out, nil
}

// Decoder 按组缓存分片，凑齐 k 个即重建。
type Decoder struct {
	groups map[uint32]*group
	order  []uint32 // FIFO 淘汰
	maxGroups int
}

type group struct {
	k, m   int
	origLen int
	shards [][]byte
	have   int
	done   bool
	data   []byte
}

func NewDecoder() *Decoder {
	return &Decoder{groups: make(map[uint32]*group), maxGroups: 64}
}

var ErrNeedMore = errors.New("fec: need more shards")

// Feed 输入一个线格式分片；若该组由此可重建，返回原始数据与 groupID。
func (d *Decoder) Feed(pkt []byte) (gid uint32, data []byte, err error) {
	if len(pkt) < HeaderLen+1 {
		return 0, nil, errors.New("fec: short shard")
	}
	gid = binary.BigEndian.Uint32(pkt[0:4])
	idx, k, m := int(pkt[4]), int(pkt[5]), int(pkt[6])
	origLen := int(binary.BigEndian.Uint16(pkt[7:9]))
	if idx >= k+m || k < 1 || origLen < 1 {
		return 0, nil, errors.New("fec: bad shard header")
	}
	g := d.groups[gid]
	if g == nil {
		if len(d.order) >= d.maxGroups {
			delete(d.groups, d.order[0])
			d.order = d.order[1:]
		}
		g = &group{k: k, m: m, origLen: origLen, shards: make([][]byte, k+m)}
		d.groups[gid] = g
		d.order = append(d.order, gid)
	}
	if g.done {
		return gid, g.data, nil
	}
	if g.shards[idx] != nil {
		return 0, nil, ErrNeedMore // 重复分片
	}
	g.shards[idx] = pkt[HeaderLen:]
	g.have++
	if g.have < g.k {
		return 0, nil, ErrNeedMore
	}
	// 重建
	if g.k != k || g.m != m {
		return 0, nil, errors.New("fec: group params mismatch")
	}
	rs, err := reedsolomon.New(g.k, g.m)
	if err != nil {
		return 0, nil, err
	}
	if err := rs.Reconstruct(g.shards); err != nil {
		return 0, nil, fmt.Errorf("fec: reconstruct: %w", err)
	}
	buf := make([]byte, 0, g.origLen)
	for i := 0; i < g.k && len(buf) < g.origLen; i++ {
		need := g.origLen - len(buf)
		if need > len(g.shards[i]) {
			need = len(g.shards[i])
		}
		buf = append(buf, g.shards[i][:need]...)
	}
	g.done, g.data = true, buf
	return gid, buf, nil
}

// Missing 返回某组缺失的分片索引（用于 NACK 重请求）；组不存在返回 nil。
func (d *Decoder) Missing(gid uint32) []int {
	g := d.groups[gid]
	if g == nil || g.done {
		return nil
	}
	var out []int
	for i, s := range g.shards {
		if s == nil {
			out = append(out, i)
		}
	}
	return out
}