package client

import (
	"context"
	"log"
	"math"
	"time"

	"github.com/sagernet/quic-go"

	"xu/internal/proto"
)

const (
	autoSampleEvery = 2 * time.Second
	autoRiseAfter   = 10 * time.Second
	autoFallAfter   = 60 * time.Second
	autoHoldFor     = 2 * time.Minute
	autoMinPackets  = 40
	autoMinSent     = 40
	autoMinLost     = 2
	autoRiseLoss    = 0.02
	autoFallLoss    = 0.008
)

type lossWindow struct {
	sent, lost uint64
	rtt        time.Duration
	high, low  time.Duration
	lastSwitch time.Time
}

type counterDelta struct {
	sent, lost uint64
	set        bool
}

func (d *counterDelta) sample(sent, lost uint64) (uint64, uint64) {
	ds, dl := sent, lost
	if d.set && sent >= d.sent {
		ds = sent - d.sent
		// QUIC 的 PacketsLost 在迟到包到达后可能下降，不能按单调计数器处理。
		if lost >= d.lost {
			dl = lost - d.lost
		} else {
			dl = 0
		}
	}
	d.sent, d.lost, d.set = sent, lost, true
	return ds, dl
}

// next 只在双方都有足够样本时升降级；高/低阈值与保持时间防止来回切换。
func (w *lossWindow) next(now time.Time, localSent, localLost uint64, localRTT time.Duration, peer proto.Metrics, fec bool) (wantFEC bool, ok bool) {
	if localSent < autoMinSent || peer.Packets < autoMinPackets || localLost > localSent || peer.Lost > peer.Packets {
		w.high, w.low = 0, 0
		return fec, false
	}
	loss := math.Max(float64(localLost)/float64(localSent), float64(peer.Lost)/float64(peer.Packets))
	rtt := localRTT
	if peer.RTTMillis > 0 {
		rtt = max(rtt, time.Duration(peer.RTTMillis)*time.Millisecond)
	}
	w.sent, w.lost, w.rtt = localSent+peer.Packets, localLost+peer.Lost, rtt
	if !fec && loss >= autoRiseLoss && localLost+peer.Lost >= autoMinLost && rtt > 0 {
		w.high += autoSampleEvery
		w.low = 0
	} else if fec && loss <= autoFallLoss {
		w.low += autoSampleEvery
		w.high = 0
	} else {
		w.high, w.low = 0, 0
	}
	if now.Sub(w.lastSwitch) < autoHoldFor && !w.lastSwitch.IsZero() {
		return fec, false
	}
	if !fec && w.high >= autoRiseAfter {
		return true, true
	}
	if fec && w.low >= autoFallAfter {
		return false, true
	}
	return fec, false
}

func report(ctx context.Context, conn *quic.Conn, m proto.Metrics) (proto.Metrics, error) {
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		return proto.Metrics{}, err
	}
	st.SetDeadline(time.Now().Add(5 * time.Second))
	if err := proto.WriteMetrics(st, m); err != nil {
		st.Close()
		return proto.Metrics{}, err
	}
	peer, err := proto.ReadMetrics(st)
	st.Close()
	return peer, err
}

func probe(conn *quic.Conn, count int) error {
	for range count {
		if err := conn.SendDatagram(make([]byte, 32)); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) monitor(ctx context.Context, initial *quic.Conn, initialFEC bool, seq uint64) {
	conn := initial
	fec := initialFEC
	var window lossWindow
	var localDelta, peerDelta counterDelta
	ticker := time.NewTicker(autoSampleEvery)
	defer ticker.Stop()
	probeTick := time.NewTicker(50 * time.Millisecond)
	defer probeTick.Stop()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-conn.Context().Done():
				return
			case <-probeTick.C:
				_ = probe(conn, 1)
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-conn.Context().Done():
			return // 重连后的会话重新启动监控
		case <-ticker.C:
		}
		stats := conn.ConnectionStats()
		local := proto.Metrics{Packets: stats.PacketsSent, Lost: stats.PacketsLost,
			RTTMillis: uint32(stats.SmoothedRTT / time.Millisecond), FEC: fec}
		peer, err := report(ctx, conn, local)
		if err != nil {
			continue
		}
		local.Packets, local.Lost = localDelta.sample(local.Packets, local.Lost)
		peer.Packets, peer.Lost = peerDelta.sample(peer.Packets, peer.Lost)
		if peer.Packets == 0 {
			continue
		}
		want, ok := window.next(time.Now(), local.Packets, local.Lost,
			time.Duration(local.RTTMillis)*time.Millisecond, peer, fec)
		if !ok || want == fec {
			continue
		}
		mode := "quic"
		if want {
			mode = "udpfec"
		}
		log.Printf("xu auto: measured loss %.2f%%, RTT %s, negotiating %s",
			100*float64(window.lost)/float64(max(window.sent, 1)), window.rtt, mode)
		next, err := c.negotiate(ctx, conn, want)
		if err != nil {
			window.lastSwitch = time.Now() // 失败也退避，防止打摆子
			window.high, window.low = 0, 0
			log.Printf("xu auto: switch to %s failed, keeping current transport: %v", mode, err)
			continue
		}
		c.mu.Lock()
		if c.conn != conn || c.seq != seq {
			c.mu.Unlock()
			next.CloseWithError(0, "superseded auto session")
			return
		}
		c.seq++
		c.conn, c.mode, c.fecCap = next, mode, true
		seq = c.seq
		c.mu.Unlock()
		conn, fec = next, want
		window.lastSwitch = time.Now()
		window.high, window.low = 0, 0
		log.Printf("xu auto: transport=%s (old live streams stay connected)", mode)
		go c.monitor(ctx, next, want, seq)
		return
	}
}

// negotiate 先在新通道完成 QUIC+TLS+PSK，再通过旧通道明确确认，最后原子替换。
// 任一步失败都不会动现有会话。
func (c *Client) negotiate(ctx context.Context, old *quic.Conn, fec bool) (*quic.Conn, error) {
	next, err := c.connect(ctx, fec)
	if err != nil {
		return nil, err
	}
	st, err := old.OpenStreamSync(ctx)
	if err == nil {
		st.SetDeadline(time.Now().Add(5 * time.Second))
		if err = proto.WriteSwitch(st, fec); err == nil {
			err = proto.ReadSwitchAck(st)
		}
		st.Close()
	}
	if err != nil {
		next.CloseWithError(0, "switch not confirmed")
		return nil, err
	}
	return next, nil
}
