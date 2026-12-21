package media_test

import (
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/media"
)

type virtualClock struct {
	now time.Time
}

func newVirtualClock() *virtualClock {
	return &virtualClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *virtualClock) Now() time.Time {
	return c.now
}

func (c *virtualClock) Advance(d time.Duration) {
	c.now = c.now.Add(d)
}

func bytesForKbps(kbps int, window time.Duration) uint64 {
	return uint64(float64(kbps) * 1000.0 * window.Seconds() / 8.0)
}

func TestBWEColdStartRTTiers(t *testing.T) {
	cases := []struct {
		name      string
		rtt       time.Duration
		minKbps   int
		maxKbps   int
		wantState media.LinkState
	}{
		{
			name:      "lan_low_rtt_fast_start",
			rtt:       4 * time.Millisecond,
			minKbps:   12000,
			maxKbps:   20000,
			wantState: media.LinkStateFast,
		},
		{
			name:      "wan_moderate_rtt_normal_start",
			rtt:       45 * time.Millisecond,
			minKbps:   3500,
			maxKbps:   7000,
			wantState: media.LinkStateNormal,
		},
		{
			name:      "wan_high_rtt_conservative_start",
			rtt:       140 * time.Millisecond,
			minKbps:   1000,
			maxKbps:   3000,
			wantState: media.LinkStateNormal,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clk := newVirtualClock()
			bwe := media.NewBandwidthEstimator(media.BWEConfig{Now: clk.Now})
			snap := bwe.ObserveFeedback(media.NetworkFeedbackObservation{
				RTT:            tc.rtt,
				FramesReceived: 1,
			})
			if !snap.HasFeedback {
				t.Fatal("HasFeedback = false, want true")
			}
			if snap.EstimatedKbps < tc.minKbps || snap.EstimatedKbps > tc.maxKbps {
				t.Fatalf("cold-start EstimatedKbps = %d, want in [%d, %d]", snap.EstimatedKbps, tc.minKbps, tc.maxKbps)
			}
			if snap.LinkState != tc.wantState {
				t.Fatalf("cold-start LinkState = %q, want %q", snap.LinkState, tc.wantState)
			}
			wantRTTMs := float64(tc.rtt) / float64(time.Millisecond)
			if snap.RTTMs != wantRTTMs || snap.MinRTTMs != wantRTTMs {
				t.Fatalf("RTTMs/MinRTTMs = (%.2f, %.2f), want (%.2f, %.2f)", snap.RTTMs, snap.MinRTTMs, wantRTTMs, wantRTTMs)
			}
		})
	}
}

func TestBWEDetectsQueueingDelayOveruseBeforeDrops(t *testing.T) {
	clk := newVirtualClock()
	bwe := media.NewBandwidthEstimator(media.BWEConfig{Now: clk.Now})

	window := 150 * time.Millisecond
	// Establish low-RTT baseline at 8ms.
	base := bwe.ObserveFeedback(media.NetworkFeedbackObservation{
		RTT:            8 * time.Millisecond,
		BytesReceived:  bytesForKbps(14000, window),
		FramesReceived: 4,
		Window:         window,
	})
	if base.LinkState != media.LinkStateFast {
		t.Fatalf("baseline LinkState = %q, want fast", base.LinkState)
	}

	// Inject rising queueing delay with zero frame drops.
	var snap media.BWESnapshot
	for i := 1; i <= 5; i++ {
		clk.Advance(window)
		snap = bwe.ObserveFeedback(media.NetworkFeedbackObservation{
			RTT:             time.Duration(8+i*10) * time.Millisecond,
			BytesReceived:   bytesForKbps(6000, window),
			FramesReceived:  4,
			Window:          window,
			QueueDelayDelta: 12 * time.Millisecond,
		})
	}
	if !snap.Overusing {
		t.Fatalf("expected Overusing=true under persistent queueing delay, got %+v", snap)
	}
	if snap.LinkState != media.LinkStateCongested {
		t.Fatalf("LinkState = %q, want congested", snap.LinkState)
	}
	if snap.EstimatedKbps >= base.EstimatedKbps/2 {
		t.Fatalf("EstimatedKbps = %d did not back off significantly from baseline %d", snap.EstimatedKbps, base.EstimatedKbps)
	}
}

func TestBWEStepChangeChaos20To4To15Mbps(t *testing.T) {
	clk := newVirtualClock()
	bwe := media.NewBandwidthEstimator(media.BWEConfig{Now: clk.Now})

	window := 150 * time.Millisecond
	// Phase 1: Healthy 20 Mbps LAN (4ms RTT).
	var snap media.BWESnapshot
	for range 12 {
		clk.Advance(window)
		snap = bwe.ObserveFeedback(media.NetworkFeedbackObservation{
			RTT:            4 * time.Millisecond,
			BytesReceived:  bytesForKbps(18000, window),
			FramesReceived: 5,
			Window:         window,
		})
	}
	if snap.EstimatedKbps < 15000 || snap.LinkState != media.LinkStateFast {
		t.Fatalf("phase 1 (20 Mbps): got %+v, want >=15000 kbps and fast", snap)
	}

	// Phase 2: Sudden bottleneck drop to 4 Mbps (queueing builds, throughput caps at 4 Mbps).
	for i := range 12 {
		clk.Advance(window)
		rtt := time.Duration(4+min(i+1, 5)*10) * time.Millisecond
		qDelta := 14 * time.Millisecond
		if i >= 6 {
			qDelta = 6 * time.Millisecond
		}
		snap = bwe.ObserveFeedback(media.NetworkFeedbackObservation{
			RTT:             rtt,
			BytesReceived:   bytesForKbps(4000, window),
			FramesReceived:  4,
			Window:          window,
			QueueDelayDelta: qDelta,
		})
	}
	if snap.EstimatedKbps > 4500 {
		t.Fatalf("phase 2 (4 Mbps bottleneck): EstimatedKbps = %d, want <= 4500", snap.EstimatedKbps)
	}
	if snap.LinkState != media.LinkStateCongested {
		t.Fatalf("phase 2 LinkState = %q, want congested", snap.LinkState)
	}

	// Phase 3: Link recovers to 15 Mbps (queue drains, RTT settles back near 4ms).
	for i := range 45 {
		clk.Advance(window)
		rtt := 5 * time.Millisecond
		qDelta := time.Duration(0)
		if i < 2 {
			qDelta = -10 * time.Millisecond
		}
		delivered := min(15000, max(4000, snap.EstimatedKbps))
		snap = bwe.ObserveFeedback(media.NetworkFeedbackObservation{
			RTT:             rtt,
			BytesReceived:   bytesForKbps(delivered, window),
			FramesReceived:  5,
			Window:          window,
			QueueDelayDelta: qDelta,
		})
	}
	if snap.Overusing {
		t.Fatalf("phase 3 (15 Mbps recovery): still Overusing: %+v", snap)
	}
	if snap.EstimatedKbps < 11000 {
		t.Fatalf("phase 3 (15 Mbps recovery): EstimatedKbps = %d, want >= 11000", snap.EstimatedKbps)
	}
	if snap.LinkState != media.LinkStateFast {
		t.Fatalf("phase 3 LinkState = %q, want fast", snap.LinkState)
	}
}

func TestBWEReactsToDropsAndRTTImpairmentAndRecovers(t *testing.T) {
	clk := newVirtualClock()
	bwe := media.NewBandwidthEstimator(media.BWEConfig{Now: clk.Now})

	window := 150 * time.Millisecond
	start := bwe.ObserveFeedback(media.NetworkFeedbackObservation{
		RTT:            10 * time.Millisecond,
		BytesReceived:  bytesForKbps(14000, window),
		FramesReceived: 5,
		Window:         window,
	})

	// Simulate transport drops + viewer drops + RTT spike.
	clk.Advance(window)
	bwe.ObserveSend(media.SendObservation{
		QueuedFrames:  12,
		QueueCapacity: 16,
		DroppedFrames: 2,
		SendDuration:  30 * time.Millisecond,
	})
	impaired := bwe.ObserveFeedback(media.NetworkFeedbackObservation{
		RTT:            95 * time.Millisecond,
		BytesReceived:  bytesForKbps(3000, window),
		FramesReceived: 2,
		Window:         window,
		FramesDropped:  2,
	})
	if impaired.LinkState != media.LinkStateCongested {
		t.Fatalf("impaired LinkState = %q, want congested", impaired.LinkState)
	}
	if impaired.EstimatedKbps >= start.EstimatedKbps/2 {
		t.Fatalf("impaired EstimatedKbps = %d, want significant drop from %d", impaired.EstimatedKbps, start.EstimatedKbps)
	}
	if impaired.EstimatedKbps != min(impaired.DelayTargetKbps, impaired.LossTargetKbps) {
		t.Fatalf("EstimatedKbps = %d, want min(delay=%d, loss=%d)", impaired.EstimatedKbps, impaired.DelayTargetKbps, impaired.LossTargetKbps)
	}

	// Recover after drops stop and RTT normalizes.
	var recovered media.BWESnapshot
	for range 30 {
		clk.Advance(window)
		bwe.ObserveSend(media.SendObservation{
			QueuedFrames:  0,
			QueueCapacity: 16,
			SendDuration:  2 * time.Millisecond,
		})
		recovered = bwe.ObserveFeedback(media.NetworkFeedbackObservation{
			RTT:            10 * time.Millisecond,
			BytesReceived:  bytesForKbps(10000, window),
			FramesReceived: 5,
			Window:         window,
		})
	}
	if recovered.EstimatedKbps <= impaired.EstimatedKbps*2 {
		t.Fatalf("recovered EstimatedKbps = %d did not climb cleanly from impaired %d", recovered.EstimatedKbps, impaired.EstimatedKbps)
	}
	if recovered.LinkState == media.LinkStateCongested {
		t.Fatalf("recovered LinkState = congested, want fast/normal: %+v", recovered)
	}
}

func TestBWERenderBacklogTriggersBackoff(t *testing.T) {
	clk := newVirtualClock()
	bwe := media.NewBandwidthEstimator(media.BWEConfig{Now: clk.Now})
	window := 150 * time.Millisecond

	initSnap := bwe.ObserveFeedback(media.NetworkFeedbackObservation{
		RTT:            5 * time.Millisecond,
		BytesReceived:  bytesForKbps(15000, window),
		FramesReceived: 5,
		Window:         window,
	})

	var snap media.BWESnapshot
	for range 4 {
		clk.Advance(window)
		snap = bwe.ObserveFeedback(media.NetworkFeedbackObservation{
			RTT:            5 * time.Millisecond,
			BytesReceived:  bytesForKbps(12000, window),
			FramesReceived: 4,
			Window:         window,
			RenderBacklog:  4,
		})
	}
	if snap.EstimatedKbps >= initSnap.EstimatedKbps {
		t.Fatalf("EstimatedKbps = %d did not back off under sustained RenderBacklog (start=%d)", snap.EstimatedKbps, initSnap.EstimatedKbps)
	}
}

func TestBWEMinRTTSlidingWindowAgesOutStaleBaseline(t *testing.T) {
	clk := newVirtualClock()
	bwe := media.NewBandwidthEstimator(media.BWEConfig{
		Now:          clk.Now,
		MinRTTWindow: 10 * time.Second,
	})

	bwe.ObserveFeedback(media.NetworkFeedbackObservation{
		RTT:            5 * time.Millisecond,
		FramesReceived: 1,
	})

	// Route shifts to steady 35ms RTT for > 10s with zero queueing delta.
	var snap media.BWESnapshot
	for range 25 {
		clk.Advance(500 * time.Millisecond)
		snap = bwe.ObserveFeedback(media.NetworkFeedbackObservation{
			RTT:            35 * time.Millisecond,
			BytesReceived:  bytesForKbps(6000, 500*time.Millisecond),
			FramesReceived: 10,
			Window:         500 * time.Millisecond,
		})
	}
	if snap.MinRTTMs < 30 || snap.MinRTTMs > 40 {
		t.Fatalf("MinRTTMs = %.2f after >10s at 35ms, want ~35ms", snap.MinRTTMs)
	}
	if snap.Overusing {
		t.Fatalf("steady 35ms route should not remain Overusing after baseline expires: %+v", snap)
	}
}

func TestBWETransportUpgradeResetsBaselineAndReProbesFast(t *testing.T) {
	clk := newVirtualClock()
	bwe := media.NewBandwidthEstimator(media.BWEConfig{Now: clk.Now})
	window := 150 * time.Millisecond

	// Degraded SSH session: 90ms RTT + drops -> congested and low estimate.
	bwe.ObserveFeedback(media.NetworkFeedbackObservation{
		RTT:            90 * time.Millisecond,
		BytesReceived:  bytesForKbps(1500, window),
		FramesReceived: 3,
		Window:         window,
		FramesDropped:  2,
	})
	before := bwe.Snapshot()
	if before.LinkState != media.LinkStateCongested || before.EstimatedKbps > 3000 {
		t.Fatalf("pre-upgrade snapshot = %+v, want congested <= 3000 kbps", before)
	}

	// Hot-upgrade from SSH to QUIC.
	clk.Advance(200 * time.Millisecond)
	bwe.OnTransportUpgrade()

	// First QUIC RTT echo arrives at 4ms -> immediate fast cold-start!
	clk.Advance(10 * time.Millisecond)
	after := bwe.ObserveFeedback(media.NetworkFeedbackObservation{
		RTT:            4 * time.Millisecond,
		FramesReceived: 1,
	})
	if after.LinkState != media.LinkStateFast {
		t.Fatalf("post-QUIC LinkState = %q, want fast", after.LinkState)
	}
	if after.EstimatedKbps < 12000 {
		t.Fatalf("post-QUIC EstimatedKbps = %d, want >= 12000", after.EstimatedKbps)
	}
	if after.MinRTTMs != 4.0 || after.RTTMs != 4.0 {
		t.Fatalf("post-QUIC RTT/MinRTT = (%.2f, %.2f), want (4.0, 4.0)", after.RTTMs, after.MinRTTMs)
	}
}

func TestBWELegacySenderOnlyFallback(t *testing.T) {
	clk := newVirtualClock()
	bwe := media.NewBandwidthEstimator(media.BWEConfig{Now: clk.Now})

	initSnap := bwe.Snapshot()
	if initSnap.HasFeedback {
		t.Fatal("HasFeedback = true before any feedback")
	}

	// Sender observes sustained stalls and drops without any viewer feedback.
	var congested media.BWESnapshot
	for range 6 {
		clk.Advance(200 * time.Millisecond)
		congested = bwe.ObserveSend(media.SendObservation{
			SendDuration:  120 * time.Millisecond,
			QueuedFrames:  14,
			QueueCapacity: 16,
			DroppedFrames: 1,
		})
	}
	if congested.HasFeedback {
		t.Fatal("HasFeedback = true in sender-only fallback")
	}
	if congested.LinkState != media.LinkStateCongested {
		t.Fatalf("fallback LinkState = %q, want congested", congested.LinkState)
	}
	if congested.EstimatedKbps >= initSnap.EstimatedKbps {
		t.Fatalf("fallback EstimatedKbps = %d did not drop below initial %d", congested.EstimatedKbps, initSnap.EstimatedKbps)
	}

	// Healthy sends recover cleanly back to normal.
	var recovered media.BWESnapshot
	for range 25 {
		clk.Advance(200 * time.Millisecond)
		recovered = bwe.ObserveSend(media.SendObservation{
			SendDuration:  3 * time.Millisecond,
			QueuedFrames:  0,
			QueueCapacity: 16,
		})
	}
	if recovered.LinkState != media.LinkStateNormal {
		t.Fatalf("recovered fallback LinkState = %q, want normal", recovered.LinkState)
	}
	if recovered.EstimatedKbps <= congested.EstimatedKbps {
		t.Fatalf("recovered fallback EstimatedKbps = %d did not rise above %d", recovered.EstimatedKbps, congested.EstimatedKbps)
	}
}
