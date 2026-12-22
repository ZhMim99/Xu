package proto

import (
	"bytes"
	"testing"
)

func TestControlRoundTrip(t *testing.T) {
	var b bytes.Buffer
	in := Metrics{Packets: 123456, Lost: 321, RTTMillis: 250, FEC: true}
	if err := WriteMetrics(&b, in); err != nil {
		t.Fatal(err)
	}
	out, err := ReadMetrics(&b)
	if err != nil || out != in {
		t.Fatalf("metrics=%+v err=%v", out, err)
	}
	b.Reset()
	if err := WriteSwitch(&b, true); err != nil {
		t.Fatal(err)
	}
	fec, err := ReadSwitch(&b)
	if err != nil || !fec {
		t.Fatalf("switch=%v err=%v", fec, err)
	}
	b.Reset()
	if err := WriteSwitchAck(&b); err != nil {
		t.Fatal(err)
	}
	if err := ReadSwitchAck(&b); err != nil {
		t.Fatal(err)
	}
}

func TestControlRejectsBadFrames(t *testing.T) {
	bad := make([]byte, metricsLen)
	bad[0], bad[1] = Version+1, CmdMetrics
	if _, err := ReadMetrics(bytes.NewReader(bad)); err == nil {
		t.Fatal("bad version accepted")
	}
	if _, err := ReadSwitch(bytes.NewReader([]byte{Version, CmdSwitch, 2, 0})); err == nil {
		t.Fatal("bad mode accepted")
	}
	if err := ReadSwitchAck(bytes.NewReader([]byte{Version, CmdSwitch, 0, 0})); err == nil {
		t.Fatal("bad ack accepted")
	}
}
