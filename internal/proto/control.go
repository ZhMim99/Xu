package proto

import (
	"encoding/binary"
	"fmt"
	"io"
)

const (
	CmdMetrics byte = 0x7e
	CmdSwitch  byte = 0x7f

	TransportQUIC byte = 0
	TransportFEC  byte = 1

	metricsLen = 25
)

// Metrics 是认证后的加密 QUIC 控制流中的测量报告。
// Packets/Lost 是发送侧累计值，使对端能计算真正影响自己的方向。
type Metrics struct {
	Packets   uint64
	Lost      uint64
	RTTMillis uint32
	FEC       bool
}

func WriteMetrics(w io.Writer, m Metrics) error {
	b := make([]byte, metricsLen)
	b[0], b[1] = Version, CmdMetrics
	binary.BigEndian.PutUint64(b[3:11], m.Packets)
	binary.BigEndian.PutUint64(b[11:19], m.Lost)
	binary.BigEndian.PutUint32(b[19:23], m.RTTMillis)
	if m.FEC {
		b[24] = TransportFEC
	}
	_, err := w.Write(b)
	return err
}

func ReadMetrics(r io.Reader) (Metrics, error) {
	b := make([]byte, metricsLen)
	if _, err := io.ReadFull(r, b); err != nil {
		return Metrics{}, err
	}
	if b[0] != Version || b[1] != CmdMetrics || b[2] != 0 || b[23] != 0 || b[24] > TransportFEC {
		return Metrics{}, fmt.Errorf("proto: invalid metrics frame")
	}
	return Metrics{Packets: binary.BigEndian.Uint64(b[3:11]), Lost: binary.BigEndian.Uint64(b[11:19]),
		RTTMillis: binary.BigEndian.Uint32(b[19:23]), FEC: b[24] == TransportFEC}, nil
}

func WriteSwitch(w io.Writer, fec bool) error {
	mode := TransportQUIC
	if fec {
		mode = TransportFEC
	}
	_, err := w.Write([]byte{Version, CmdSwitch, mode, 0})
	return err
}

func WriteSwitchAck(w io.Writer) error {
	_, err := w.Write([]byte{Version, CmdSwitch, 1, 0})
	return err
}

func ReadSwitchAck(r io.Reader) error {
	b := make([]byte, 4)
	if _, err := io.ReadFull(r, b); err != nil {
		return err
	}
	if b[0] != Version || b[1] != CmdSwitch || b[2] != 1 || b[3] != 0 {
		return fmt.Errorf("proto: invalid switch acknowledgement")
	}
	return nil
}

func ReadSwitch(r io.Reader) (bool, error) {
	b := make([]byte, 4)
	if _, err := io.ReadFull(r, b); err != nil {
		return false, err
	}
	if b[0] != Version || b[1] != CmdSwitch || b[2] > TransportFEC || b[3] != 0 {
		return false, fmt.Errorf("proto: invalid switch frame")
	}
	return b[2] == TransportFEC, nil
}
