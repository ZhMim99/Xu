// Package auth 实现基于预共享密钥(PSK)的 1-RTT 连接认证。
// 帧格式: magic(4) unix_ts(8,BE) nonce(16) HMAC-SHA256(psk, magic||ts||nonce)(32)
// 服务端校验时间窗口 + HMAC + nonce 防重放，回应 1 字节状态。
package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

var Magic = [4]byte{'X', 'U', 0x01, 0x00}

const FrameLen = 4 + 8 + 16 + sha256.Size

const (
	RespOK       byte = 0
	RespDenied   byte = 1
	RespReplay   byte = 2
	RespBadFrame byte = 3
)

// WriteAuth 生成并发送认证帧。
func WriteAuth(w io.Writer, psk []byte) error {
	var frame [FrameLen]byte
	copy(frame[:4], Magic[:])
	binary.BigEndian.PutUint64(frame[4:12], uint64(time.Now().Unix()))
	if _, err := rand.Read(frame[12:28]); err != nil {
		return err
	}
	mac := hmac.New(sha256.New, psk)
	mac.Write(frame[:28])
	copy(frame[28:], mac.Sum(nil))
	_, err := w.Write(frame[:])
	return err
}

// ReplayCache 在时间窗口内拒绝重复 nonce。
type ReplayCache struct {
	mu     sync.Mutex
	seen   map[[16]byte]int64
	window time.Duration
}

func NewReplayCache(window time.Duration) *ReplayCache {
	return &ReplayCache{seen: make(map[[16]byte]int64), window: window}
}

func (c *ReplayCache) check(nonce [16]byte, ts int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now().Unix()
	if len(c.seen) > 4096 {
		for k, t := range c.seen {
			if now-t > int64(c.window.Seconds())*2 {
				delete(c.seen, k)
			}
		}
	}
	if _, dup := c.seen[nonce]; dup {
		return false
	}
	c.seen[nonce] = ts
	return true
}

// Verify 读取并校验认证帧；返回应回给客户端的状态码。
func Verify(r io.Reader, psk []byte, window time.Duration, cache *ReplayCache) (byte, error) {
	var frame [FrameLen]byte
	if _, err := io.ReadFull(r, frame[:]); err != nil {
		return RespBadFrame, err
	}
	if string(frame[:4]) != string(Magic[:]) {
		return RespBadFrame, errors.New("auth: bad magic")
	}
	ts := int64(binary.BigEndian.Uint64(frame[4:12]))
	now := time.Now().Unix()
	if ts > now+int64(window.Seconds()) || now-ts > int64(window.Seconds()) {
		return RespDenied, fmt.Errorf("auth: timestamp out of window (skew %ds)", now-ts)
	}
	mac := hmac.New(sha256.New, psk)
	mac.Write(frame[:28])
	if !hmac.Equal(mac.Sum(nil), frame[28:]) {
		return RespDenied, errors.New("auth: hmac mismatch")
	}
	var nonce [16]byte
	copy(nonce[:], frame[12:28])
	if cache != nil && !cache.check(nonce, ts) {
		return RespReplay, errors.New("auth: replayed nonce")
	}
	return RespOK, nil
}