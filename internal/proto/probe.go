package proto

import "encoding/binary"

// 丢包探测走 QUIC DATAGRAM：客户端发带序号的探测包，服务端回显序号和累计收到数。
// 不依赖 quic-go 的 PacketsLost（纯 ACK 包丢失不计入，会严重低估）。
const (
	probeMagic = "XUPR"
	probeLen   = 32
)

// Probe 序号从 1 开始；Received 仅在回显中非零。
type Probe struct{ Seq, Received uint32 }

func EncodeProbe(p Probe) []byte {
	b := make([]byte, probeLen)
	copy(b, probeMagic)
	binary.BigEndian.PutUint32(b[4:], p.Seq)
	binary.BigEndian.PutUint32(b[8:], p.Received)
	return b
}

func DecodeProbe(b []byte) (Probe, bool) {
	if len(b) != probeLen || string(b[:4]) != probeMagic {
		return Probe{}, false
	}
	return Probe{binary.BigEndian.Uint32(b[4:]), binary.BigEndian.Uint32(b[8:])}, true
}
