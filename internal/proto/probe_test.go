package proto

import "testing"

func TestProbeRoundTripAndReject(t *testing.T) {
	in := Probe{Seq: 123456789, Received: 42}
	out, ok := DecodeProbe(EncodeProbe(in))
	if !ok || out != in {
		t.Fatalf("probe=%+v ok=%v", out, ok)
	}
	for _, bad := range [][]byte{nil, make([]byte, probeLen-1), make([]byte, probeLen+1), []byte("BAD!" + string(make([]byte, probeLen-4)))} {
		if _, ok := DecodeProbe(bad); ok {
			t.Fatalf("accepted invalid probe %q", bad)
		}
	}
}
