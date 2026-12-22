package fec

import (
	"bytes"
	"crypto/rand"
	"testing"
)

func TestRoundTripNoLoss(t *testing.T) {
	enc, _ := NewEncoder(4, 2)
	dec := NewDecoder()
	data := make([]byte, 3000)
	rand.Read(data)
	shards, err := enc.Encode(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(shards) != 6 {
		t.Fatalf("want 6 shards, got %d", len(shards))
	}
	var got []byte
	for _, s := range shards[:4] { // 只喂数据分片
		_, d, err := dec.Feed(s)
		if err == nil {
			got = d
		}
	}
	if !bytes.Equal(got, data) {
		t.Fatal("no-loss roundtrip mismatch")
	}
}

func TestRecoverLoss(t *testing.T) {
	enc, _ := NewEncoder(4, 2)
	data := make([]byte, 4001) // 非整除长度
	rand.Read(data)
	shards, _ := enc.Encode(data)
	// 丢掉 2 个数据分片（idx 0,2），用修复分片补
	dec := NewDecoder()
	var got []byte
	for i, s := range shards {
		if i == 0 || i == 2 {
			continue
		}
		_, d, err := dec.Feed(s)
		if err == nil {
			got = d
		}
	}
	if !bytes.Equal(got, data) {
		t.Fatal("loss recovery mismatch")
	}
}

func TestTooMuchLoss(t *testing.T) {
	enc, _ := NewEncoder(4, 2)
	data := make([]byte, 1000)
	rand.Read(data)
	shards, _ := enc.Encode(data)
	dec := NewDecoder()
	// 丢 3 个（超过 m=2）：无法重建
	for i, s := range shards {
		if i < 3 {
			continue
		}
		if _, _, err := dec.Feed(s); err == nil {
			t.Fatal("should not reconstruct with 3 losses")
		}
	}
	missing := dec.Missing(1)
	if len(missing) != 3 {
		t.Fatalf("missing want 3, got %v", missing)
	}
}

func TestZeroParity(t *testing.T) {
	enc, _ := NewEncoder(3, 0)
	dec := NewDecoder()
	data := []byte("hello xu fec")
	shards, _ := enc.Encode(data)
	var got []byte
	for _, s := range shards {
		if _, d, err := dec.Feed(s); err == nil {
			got = d
		}
	}
	if !bytes.Equal(got, data) {
		t.Fatal("m=0 roundtrip mismatch")
	}
}

func TestDuplicateAndEviction(t *testing.T) {
	enc, _ := NewEncoder(2, 1)
	dec := NewDecoder()
	data := []byte("abc")
	shards, _ := enc.Encode(data)
	dec.Feed(shards[0])
	if _, _, err := dec.Feed(shards[0]); err != ErrNeedMore {
		t.Fatalf("duplicate should be ErrNeedMore, got %v", err)
	}
	// 淘汰：塞满 maxGroups 后旧组被清
	for i := 0; i < 70; i++ {
		s, _ := enc.Encode([]byte{byte(i)})
		dec.Feed(s[0])
	}
	if len(dec.groups) > 64 {
		t.Fatalf("eviction failed: %d groups", len(dec.groups))
	}
}