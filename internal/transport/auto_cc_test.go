package transport

import (
	"testing"
	"time"

	"github.com/sagernet/quic-go/congestion"
)

func TestAutoCCCompensation(t *testing.T) {
	a := NewAutoCC(1200).(*autoCC)
	now := time.Now().Unix()
	// 样本不足：不补偿
	a.noteEvent(now, 10, 10)
	if a.ackRate != 1 {
		t.Fatalf("insufficient samples should keep ackRate=1, got %f", a.ackRate)
	}
	// 干净线路：ackRate≈1（同秒累计含上一组 10/10 样本：210/220≈0.955）
	a.noteEvent(now, 200, 0)
	if a.ackRate < 0.95 {
		t.Fatalf("clean path ackRate should be >=0.95, got %f", a.ackRate)
	}
	// 30% 丢包（累计 910/1220≈0.746）→ 窗口温和放大
	a.noteEvent(now, 700, 300)
	if a.ackRate < 0.70 || a.ackRate > 0.78 {
		t.Fatalf("mixed-loss ackRate should ~0.75, got %f", a.ackRate)
	}
	// 持续重丢包直至累计比率触及钳制下限 0.4（最大补偿 2.5x，防失控）
	a.noteEvent(now, 100, 900)
	a.noteEvent(now, 100, 2000)
	if a.ackRate != autoMinAckRate {
		t.Fatalf("heavy loss should clamp to %f, got %f", autoMinAckRate, a.ackRate)
	}
	// 窗口随时间衰减：5s 后旧槽过期
	a.noteEvent(now+10, 100, 0)
	if a.ackRate != 1 {
		t.Fatalf("old slots should expire, ackRate back to 1, got %f", a.ackRate)
	}
	// 窗口函数一致性（新秒槽干净起步）
	w := a.inner.GetCongestionWindow()
	if a.window() != w {
		t.Fatalf("no compensation when clean: %d vs %d", a.window(), w)
	}
	a.noteEvent(now+10, 500, 600) // 累计 600/1200 = 50% loss → 2x
	if got := a.window(); got != w*2 {
		t.Fatalf("50%% loss window should 2x: base=%d got=%d", w, got)
	}
	_ = congestion.ByteCount(0)
}