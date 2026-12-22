package transport

import (
	"sync"
	"time"

	"github.com/sagernet/quic-go/congestion"
	"github.com/sagernet/quic-go/monotime"
	congestion2 "github.com/sagernet/sing-quic/congestion_meta2"
)

// autoCC 是 xu 的自适应拥塞控制（cc: auto）：
//   - 内嵌标准 BBR：带宽/RTT 模型自动探测线路容量，随时段/丢包自动升降 —— 自动档。
//   - 丢包补偿（借鉴 Brutal 思路但有界）：统计近 5s ACK/丢包比，
//     当丢包率升高时按 1/ackRate 放大拥塞窗口（上限 2.5x），
//     补偿随机丢包造成的窗口塌缩；线路干净时 ackRate≈1，行为与纯 BBR 一致。
//   - pacing 仍由 BBR 控制（发送速率=探测带宽×增益），不会像固定 Brutal 那样
//     在线路容量不足时恒速猛发导致重传风暴烧 CPU。
//
// 适用：丢包随时间变化的线路（如晚高峰恶化的跨境线路），无需人工声明带宽。
type autoCC struct {
	inner congestion.CongestionControlEx

	mu        sync.Mutex
	slots     [5]lossSlot
	ackRate   float64 // 0.4..1.0
	lastPrint time.Time
}

type lossSlot struct {
	sec  int64
	ack  uint64
	loss uint64
}

const (
	autoMinAckRate = 0.4 // 补偿上限 2.5x
	autoMinSamples = 50
)

// NewAutoCC 创建自适应拥塞控制。
func NewAutoCC(initialPacketSize congestion.ByteCount) congestion.CongestionControlEx {
	var inner congestion.CongestionControlEx = congestion2.NewBbrSenderWithProfile(initialPacketSize, congestion2.ProfileStandard)
	return &autoCC{inner: inner, ackRate: 1}
}

func (a *autoCC) noteEvent(sec int64, ack, loss uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := &a.slots[sec%5]
	if s.sec != sec {
		*s = lossSlot{sec: sec}
	}
	s.ack += ack
	s.loss += loss
	// 汇总近 5s
	var ta, tl uint64
	for _, sl := range a.slots {
		if sl.sec >= sec-4 {
			ta += sl.ack
			tl += sl.loss
		}
	}
	if ta+tl < autoMinSamples {
		a.ackRate = 1
		return
	}
	r := float64(ta) / float64(ta+tl)
	if r < autoMinAckRate {
		r = autoMinAckRate
	}
	if r > 1 {
		r = 1
	}
	a.ackRate = r
}

func (a *autoCC) window() congestion.ByteCount {
	w := a.inner.GetCongestionWindow()
	a.mu.Lock()
	r := a.ackRate
	a.mu.Unlock()
	if r >= 0.99 {
		return w
	}
	return congestion.ByteCount(float64(w) / r)
}

// --- CongestionControl 接口：转发 inner，窗口类方法叠加补偿 ---

func (a *autoCC) SetRTTStatsProvider(p congestion.RTTStatsProvider) { a.inner.SetRTTStatsProvider(p) }
func (a *autoCC) TimeUntilSend(inFlight congestion.ByteCount) monotime.Time {
	return a.inner.TimeUntilSend(inFlight)
}
func (a *autoCC) HasPacingBudget(now monotime.Time) bool { return a.inner.HasPacingBudget(now) }
func (a *autoCC) OnPacketSent(sentTime monotime.Time, bytesInFlight congestion.ByteCount, pn congestion.PacketNumber, bytes congestion.ByteCount, isRetransmittable bool) {
	a.inner.OnPacketSent(sentTime, bytesInFlight, pn, bytes, isRetransmittable)
}
func (a *autoCC) CanSend(bytesInFlight congestion.ByteCount) bool {
	return bytesInFlight < a.window()
}
func (a *autoCC) MaybeExitSlowStart() { a.inner.MaybeExitSlowStart() }
func (a *autoCC) OnPacketAcked(n congestion.PacketNumber, acked, prior congestion.ByteCount, t monotime.Time) {
	a.inner.OnPacketAcked(n, acked, prior, t)
}
func (a *autoCC) OnCongestionEvent(n congestion.PacketNumber, lost, prior congestion.ByteCount) {
	a.inner.OnCongestionEvent(n, lost, prior)
}
func (a *autoCC) OnRetransmissionTimeout(r bool) { a.inner.OnRetransmissionTimeout(r) }
func (a *autoCC) SetMaxDatagramSize(s congestion.ByteCount) { a.inner.SetMaxDatagramSize(s) }
func (a *autoCC) InSlowStart() bool { return a.inner.InSlowStart() }
func (a *autoCC) InRecovery() bool { return a.inner.InRecovery() }
func (a *autoCC) GetCongestionWindow() congestion.ByteCount { return a.window() }

// --- CongestionControlEx：统计丢包率 + 转发 ---

func (a *autoCC) OnCongestionEventEx(priorInFlight congestion.ByteCount, eventTime monotime.Time, acked []congestion.AckedPacketInfo, lost []congestion.LostPacketInfo) {
	var na, nl uint64
	for _, p := range acked {
		if p.BytesAcked > 0 {
			na++
		}
	}
	for _, p := range lost {
		if p.BytesLost > 0 {
			nl++
		}
	}
	if na+nl > 0 {
		a.noteEvent(time.Now().Unix(), na, nl)
	}
	a.inner.OnCongestionEventEx(priorInFlight, eventTime, acked, lost)
}
func (a *autoCC) OnPacketNeutered(pn congestion.PacketNumber) { a.inner.OnPacketNeutered(pn) }
func (a *autoCC) OnPacketsLost(leastUnacked congestion.PacketNumber) { a.inner.OnPacketsLost(leastUnacked) }
func (a *autoCC) OnAppLimited(bytesInFlight congestion.ByteCount) { a.inner.OnAppLimited(bytesInFlight) }