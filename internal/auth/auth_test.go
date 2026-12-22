package auth

import (
	"bytes"
	"testing"
	"time"
)

func TestAuthOK(t *testing.T) {
	psk := []byte("test-psk")
	var buf bytes.Buffer
	if err := WriteAuth(&buf, psk); err != nil {
		t.Fatal(err)
	}
	cache := NewReplayCache(30 * time.Second)
	status, err := Verify(&buf, psk, 30*time.Second, cache)
	if err != nil || status != RespOK {
		t.Fatalf("status=%d err=%v", status, err)
	}
}

func TestWrongPSK(t *testing.T) {
	var buf bytes.Buffer
	WriteAuth(&buf, []byte("psk-a"))
	status, err := Verify(&buf, []byte("psk-b"), 30*time.Second, NewReplayCache(30*time.Second))
	if err == nil || status != RespDenied {
		t.Fatalf("expected denial, got status=%d err=%v", status, err)
	}
}

func TestReplay(t *testing.T) {
	psk := []byte("test-psk")
	var buf bytes.Buffer
	WriteAuth(&buf, psk)
	frame := append([]byte(nil), buf.Bytes()...)
	cache := NewReplayCache(30 * time.Second)
	if s, err := Verify(bytes.NewReader(frame), psk, 30*time.Second, cache); err != nil || s != RespOK {
		t.Fatalf("first verify: %d %v", s, err)
	}
	if s, err := Verify(bytes.NewReader(frame), psk, 30*time.Second, cache); err == nil || s != RespReplay {
		t.Fatalf("replay should fail, got %d %v", s, err)
	}
}

func TestBadMagic(t *testing.T) {
	frame := make([]byte, FrameLen)
	if s, err := Verify(bytes.NewReader(frame), []byte("k"), 30*time.Second, nil); err == nil || s != RespBadFrame {
		t.Fatalf("bad magic: %d %v", s, err)
	}
}