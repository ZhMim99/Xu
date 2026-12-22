package proto

import (
	"bytes"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	cases := []struct {
		addr string
		want string
	}{
		{"example.com:443", "example.com:443"},
		{"1.2.3.4:80", "1.2.3.4:80"},
		{"[2001:db8::1]:443", "[2001:db8::1]:443"},
		{"[::1]:22", "[::1]:22"},
		{"a-b.example.org:8443", "a-b.example.org:8443"},
	}
	for _, tc := range cases {
		var buf bytes.Buffer
		if err := WriteRequest(&buf, CmdConnect, tc.addr); err != nil {
			t.Fatalf("write %s: %v", tc.addr, err)
		}
		cmd, got, err := ReadRequest(&buf)
		if err != nil || cmd != CmdConnect || got != tc.want {
			t.Fatalf("%s: got cmd=%d addr=%q err=%v", tc.addr, cmd, got, err)
		}
	}
}

func TestBadInputs(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteRequest(&buf, CmdConnect, "example.com"); err == nil {
		t.Fatal("missing port should fail")
	}
	if err := WriteRequest(&buf, CmdConnect, "example.com:0"); err == nil {
		t.Fatal("zero port should fail")
	}
	if err := WriteRequest(&buf, CmdConnect, "example.com:70000"); err == nil {
		t.Fatal("port overflow should fail")
	}
	// 错误版本
	if _, _, err := ReadRequest(bytes.NewReader([]byte{9, 1, 1})); err != ErrBadVersion {
		t.Fatalf("want ErrBadVersion, got %v", err)
	}
	// 不支持的 atyp
	if _, _, err := ReadRequest(bytes.NewReader([]byte{Version, 1, 9})); err == nil {
		t.Fatal("bad atyp should fail")
	}
	// 截断帧
	var b2 bytes.Buffer
	WriteRequest(&b2, CmdConnect, "example.com:443")
	trunc := b2.Bytes()[:5]
	if _, _, err := ReadRequest(bytes.NewReader(trunc)); err == nil {
		t.Fatal("truncated frame should fail")
	}
}

func TestResponse(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteResponse(&buf, StatusOK); err != nil {
		t.Fatal(err)
	}
	s, err := ReadResponse(&buf)
	if err != nil || s != StatusOK {
		t.Fatalf("got %d %v", s, err)
	}
	if _, err := ReadResponse(bytes.NewReader([]byte{9, 0})); err != ErrBadVersion {
		t.Fatalf("want ErrBadVersion, got %v", err)
	}
}