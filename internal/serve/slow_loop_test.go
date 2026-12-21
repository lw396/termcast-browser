package serve

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
)

type fakeAdaptiveEncoder struct {
	mu           sync.Mutex
	profile      media.EncoderProfile
	hasProfile   bool
	bitrateKbps  int
	quality      media.QualityPreset
	hwAvailable  bool
	activeEnc    string
	activeChroma media.ChromaSubsampling
	profileCalls int
	restarts     atomic.Uint64
	lastBitrate  int
	lastEnc      string
	payloadBytes int
}

func newFakeAdaptiveEncoder(hwAvailable bool) *fakeAdaptiveEncoder {
	return &fakeAdaptiveEncoder{
		hwAvailable:  hwAvailable,
		activeEnc:    "libx264",
		activeChroma: media.Chroma444,
		payloadBytes: 18000,
	}
}

func (e *fakeAdaptiveEncoder) Encode(frame *media.Frame) (*media.EncodedPacket, error) {
	e.mu.Lock()
	if e.lastBitrate != e.bitrateKbps || e.lastEnc != e.activeEnc {
		e.restarts.Add(1)
		e.lastBitrate = e.bitrateKbps
		e.lastEnc = e.activeEnc
	}
	size := e.payloadBytes
	if e.bitrateKbps > 0 {
		size = max(1200, min(24000, e.bitrateKbps*1000/8/30))
	}
	e.mu.Unlock()

	return &media.EncodedPacket{
		Codec:     media.CodecH264,
		Data:      make([]byte, size),
		Timestamp: frame.Timestamp,
		KeyFrame:  e.restarts.Load() == 1,
	}, nil
}

func (e *fakeAdaptiveEncoder) Close() error { return nil }

func (e *fakeAdaptiveEncoder) RequestKeyFrame() {}

func (e *fakeAdaptiveEncoder) RestartCount() uint64 { return e.restarts.Load() }

func (e *fakeAdaptiveEncoder) SetBitrate(kbps int) {
	e.mu.Lock()
	e.bitrateKbps = kbps
	e.mu.Unlock()
}

func (e *fakeAdaptiveEncoder) SetQuality(preset media.QualityPreset) {
	e.mu.Lock()
	e.quality = preset
	if preset == media.QualityHigh || preset == media.QualityAuto || !e.hwAvailable {
		e.activeEnc = "libx264"
		e.activeChroma = media.Chroma444
	} else {
		e.activeEnc = "h264_nvenc"
		e.activeChroma = media.Chroma420
	}
	e.mu.Unlock()
}

func (e *fakeAdaptiveEncoder) ApplyEncoderProfile(profile media.EncoderProfile) {
	e.mu.Lock()
	e.profile = profile
	e.hasProfile = true
	e.profileCalls++
	if profile.BitrateKbps > 0 {
		e.bitrateKbps = profile.BitrateKbps
	}
	if profile.PreferFullChroma || !e.hwAvailable {
		e.activeEnc = "libx264"
		e.activeChroma = media.Chroma444
	} else {
		e.activeEnc = "h264_nvenc"
		e.activeChroma = media.Chroma420
	}
	e.mu.Unlock()
}

func (e *fakeAdaptiveEncoder) ActiveEncoder() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.activeEnc
}

func (e *fakeAdaptiveEncoder) ActiveChroma() media.ChromaSubsampling {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.activeChroma
}

func (e *fakeAdaptiveEncoder) snapshot() (media.EncoderProfile, int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.profile, e.profileCalls
}

func TestSlowLoopControllerAutoCPUGuardrailAndLivePresetSwitching(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var clkMu sync.Mutex
	readClock := func() time.Time {
		clkMu.Lock()
		defer clkMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clkMu.Lock()
		now = now.Add(d)
		clkMu.Unlock()
	}

	enc := newFakeAdaptiveEncoder(true)
	sess := &statusTestSession{ctrlCh: make(chan protocol.ControlMessage, 16)}
	adaptive := newSessionAdaptive(adaptiveSpec{
		codec:           media.CodecH264,
		feedbackEnabled: true,
		now:             readClock,
	})
	metrics := newPipelineMetrics()
	bitrateCtrl := newSessionBitrateController(enc, bitrateInit{width: 2560, height: 1440, quality: media.QualityAuto})
	slowLoop := newSlowLoopController(slowLoopSpec{
		enc:         enc,
		bitrateCtrl: bitrateCtrl,
		adaptive:    adaptive,
		metrics:     metrics,
		quality:     media.QualityAuto,
		width:       2560,
		height:      1440,
		ladderCfg: media.TierLadderConfig{
			Now:            readClock,
			EncodeBudgetMs: 25.0,
			CPUHold:        2 * time.Second,
			CPURecoverHold: 10 * time.Second,
		},
	})
	status := newSessionStatusTracker(sessionStatusSpec{
		sess:        sess,
		codec:       media.CodecH264,
		enc:         enc,
		bitrateCtrl: bitrateCtrl,
		adaptive:    adaptive,
		slowLoop:    slowLoop,
		quality:     media.QualityAuto,
		metrics:     metrics,
		now:         readClock,
	})

	// Fast LAN feedback sample triggers immediate ultra 4:4:4 profile.
	ts1 := adaptive.nextPacketTimestamp()
	advance(4 * time.Millisecond)
	adaptive.observeFeedback(protocol.NetworkFeedback{
		EchoTimestampNs: int64(ts1),
		HoldTimeMs:      0.5,
		BytesReceived:   400_000,
		FramesReceived:  5,
		WindowMs:        200,
	})

	snap := status.snapshot()
	if snap.AdaptiveTier != string(media.TierUltra) || snap.Chroma != string(media.Chroma444) || snap.BitrateKbps < 12000 {
		t.Fatalf("fast LAN status = %+v, want ultra 4:4:4 >= 12000 kbps", snap)
	}

	// Sustained host CPU pressure (EncodeMs > 25ms for > 2s) triggers 4:2:0 HW fallback.
	for range 12 {
		metrics.record(frameMetricSample{codec: "h264", encodeDur: 35 * time.Millisecond, hasEncode: true, sendDur: time.Millisecond})
	}
	ts2 := adaptive.nextPacketTimestamp()
	advance(4 * time.Millisecond)
	adaptive.observeFeedback(protocol.NetworkFeedback{EchoTimestampNs: int64(ts2), HoldTimeMs: 0.5, FramesReceived: 1})
	advance(2100 * time.Millisecond)
	ts3 := adaptive.nextPacketTimestamp()
	advance(4 * time.Millisecond)
	adaptive.observeFeedback(protocol.NetworkFeedback{EchoTimestampNs: int64(ts3), HoldTimeMs: 0.5, FramesReceived: 1})

	cpuSnap := status.snapshot()
	if cpuSnap.AdaptiveTier != string(media.TierBalanced) || cpuSnap.Chroma != string(media.Chroma420) || cpuSnap.Encoder != "h264_nvenc" {
		t.Fatalf("CPU-constrained status = %+v, want balanced 4:2:0 h264_nvenc", cpuSnap)
	}

	// Live switch to low caps bitrate; live switch to high restores 4:4:4; live switch to auto returns to ultra.
	ctx := t.Context()
	if _, err := status.applyStreamSettings(ctx, protocol.StreamSettings{Quality: string(media.QualityLow)}); err != nil {
		t.Fatalf("applyStreamSettings(low) error = %v", err)
	}
	lowSnap := status.snapshot()
	if lowSnap.Quality != "low" || lowSnap.AdaptiveTier != "low" || lowSnap.BitrateKbps > 2500 || lowSnap.Chroma != "4:2:0" {
		t.Fatalf("low preset status = %+v, want low <= 2500 kbps 4:2:0", lowSnap)
	}

	if _, err := status.applyStreamSettings(ctx, protocol.StreamSettings{Quality: string(media.QualityHigh)}); err != nil {
		t.Fatalf("applyStreamSettings(high) error = %v", err)
	}
	highSnap := status.snapshot()
	if highSnap.Quality != "high" || highSnap.Chroma != "4:4:4" {
		t.Fatalf("high preset status = %+v, want high 4:4:4", highSnap)
	}

	if _, err := status.applyStreamSettings(ctx, protocol.StreamSettings{Quality: string(media.QualityAuto)}); err != nil {
		t.Fatalf("applyStreamSettings(auto) error = %v", err)
	}
	autoSnap := status.snapshot()
	if autoSnap.Quality != "auto" || autoSnap.AdaptiveTier != "ultra" || autoSnap.Chroma != "4:4:4" {
		t.Fatalf("auto preset status = %+v, want auto ultra 4:4:4", autoSnap)
	}

	// Raw session must produce nil slowLoopController.
	if rawSL := newSlowLoopController(slowLoopSpec{adaptive: nil}); rawSL != nil {
		t.Fatalf("newSlowLoopController(nil adaptive) = %+v, want nil", rawSL)
	}
}

func TestSlowLoopImpairedSessionAutoTierAdaptationAndRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()

	pipe := newImpairedPipe(impairmentProfile{
		oneWayDelay:   2 * time.Millisecond,
		kbpsCap:       0,
		queueCapacity: 16,
	})
	defer pipe.close()

	hostSess := pipe.hostSession()
	viewerSess := pipe.viewerSession()

	enc := newFakeAdaptiveEncoder(true)
	adaptive := newSessionAdaptive(adaptiveSpec{
		codec:           media.CodecH264,
		feedbackEnabled: true,
	})
	metrics := newPipelineMetrics()
	bitrateCtrl := newSessionBitrateController(enc, bitrateInit{width: 2560, height: 1440, quality: media.QualityAuto})
	slowLoop := newSlowLoopController(slowLoopSpec{
		enc:         enc,
		bitrateCtrl: bitrateCtrl,
		adaptive:    adaptive,
		metrics:     metrics,
		quality:     media.QualityAuto,
		width:       2560,
		height:      1440,
		ladderCfg: media.TierLadderConfig{
			DownHold: 300 * time.Millisecond,
			UpHold:   500 * time.Millisecond,
			Cooldown: 200 * time.Millisecond,
		},
	})
	status := newSessionStatusTracker(sessionStatusSpec{
		sess:            hostSess,
		codec:           media.CodecH264,
		enc:             enc,
		bitrateCtrl:     bitrateCtrl,
		adaptive:        adaptive,
		slowLoop:        slowLoop,
		quality:         media.QualityAuto,
		metrics:         metrics,
		metricsInterval: 80 * time.Millisecond,
	})
	if err := status.emitInitial(ctx); err != nil {
		t.Fatalf("emitInitial() error = %v", err)
	}

	framesCh := make(chan chrome.CapturedFrame, 8)
	forceKeyCh := make(chan struct{}, 2)
	var wg sync.WaitGroup

	wg.Go(func() {
		_ = pumpCapturedFrames(ctx, framePump{
			sess:             hostSess,
			frames:           framesCh,
			enc:              enc,
			forceKeyRequests: forceKeyCh,
			bitrateCtrl:      bitrateCtrl,
			adaptive:         adaptive,
			slowLoop:         slowLoop,
			metrics:          metrics,
			statusInterval:   80 * time.Millisecond,
			onStatusCheck:    status.emitIfChanged,
		})
	})

	handler := controlHandler{
		forceKeyCh: forceKeyCh,
		status:     status,
		adaptive:   adaptive,
	}
	wg.Go(func() {
		for {
			msg, err := hostSess.RecvControl(ctx)
			if err != nil {
				return
			}
			_ = handler.handle(ctx, msg)
		}
	})

	// Viewer feedback loop: echo arrived video packet timing and delivered bytes back to Host Daemon.
	wg.Go(func() {
		var (
			sentFirst  bool
			winStart   time.Time
			lastRecvAt time.Time
			lastSendTS time.Duration
			winBytes   uint64
			winFrames  uint32
		)
		for {
			pkt, err := viewerSess.RecvVideo(ctx)
			if err != nil {
				return
			}
			now := time.Now()
			if winStart.IsZero() {
				winStart = now
			}
			winBytes += uint64(len(pkt.Data))
			winFrames++

			var recvDeltaMs, sendDeltaMs float64
			if !lastRecvAt.IsZero() && pkt.Timestamp > lastSendTS {
				recvDeltaMs = float64(now.Sub(lastRecvAt)) / float64(time.Millisecond)
				sendDeltaMs = float64(pkt.Timestamp-lastSendTS) / float64(time.Millisecond)
			}
			lastRecvAt = now
			lastSendTS = pkt.Timestamp

			if !sentFirst || now.Sub(winStart) >= 100*time.Millisecond {
				sentFirst = true
				_ = viewerSess.SendControl(ctx, protocol.ControlMessage{
					Type: protocol.MessageTypeNetworkFeedback,
					NetworkFeedback: &protocol.NetworkFeedback{
						EchoTimestampNs: int64(pkt.Timestamp),
						HoldTimeMs:      0.5,
						BytesReceived:   winBytes,
						FramesReceived:  winFrames,
						WindowMs:        max(1.0, float64(now.Sub(winStart))/float64(time.Millisecond)),
						RecvDeltaMs:     recvDeltaMs,
						SendDeltaMs:     sendDeltaMs,
					},
				})
				winStart = now
				winBytes = 0
				winFrames = 0
			}
		}
	})

	// Frame producer pushing HiDPI frames at ~30fps.
	wg.Go(func() {
		ticker := time.NewTicker(33 * time.Millisecond)
		defer ticker.Stop()
		rgba := make([]byte, 16)
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				select {
				case framesCh <- chrome.CapturedFrame{Width: 2560, Height: 1440, Data: rgba, CapturedAt: now}:
				default:
				}
			}
		}
	})

	// Collect latest SessionStatus messages on the viewer side.
	var (
		statusMu sync.Mutex
		latest   protocol.SessionStatus
	)
	statusNotify := make(chan struct{}, 1)
	wg.Go(func() {
		for {
			msg, err := viewerSess.RecvControl(ctx)
			if err != nil {
				return
			}
			if msg.Type == protocol.MessageTypeSessionStatus && msg.SessionStatus != nil {
				statusMu.Lock()
				latest = *msg.SessionStatus
				statusMu.Unlock()
				signalNonBlocking(statusNotify)
			}
		}
	})

	waitStatus := func(desc string, pred func(protocol.SessionStatus) bool) protocol.SessionStatus {
		t.Helper()
		deadline := time.After(15 * time.Second)
		for {
			statusMu.Lock()
			s := latest
			statusMu.Unlock()
			if pred(s) {
				return s
			}
			select {
			case <-statusNotify:
			case <-deadline:
				t.Fatalf("timed out waiting for %s; latest status = %+v (pipeline=%+v)", desc, s, s.Pipeline)
			}
		}
	}

	// Phase 1: Fast link -> ultra 4:4:4 with raised HiDPI bitrate.
	fastStatus := waitStatus("fast ultra 4:4:4", func(s protocol.SessionStatus) bool {
		return s.LinkState == "fast" && s.AdaptiveTier == "ultra" && s.Chroma == "4:4:4" && s.BitrateKbps >= 12000
	})
	if fastStatus.Encoder != "libx264" {
		t.Fatalf("fast ultra encoder = %q, want libx264", fastStatus.Encoder)
	}
	_, callsAfterFast := enc.snapshot()

	// Phase 2: Throttle link severely -> steps down cleanly to low 4:2:0 without thrashing.
	pipe.setProfile(impairmentProfile{
		oneWayDelay:   60 * time.Millisecond,
		kbpsCap:       700,
		dropEveryN:    4,
		queueDepth:    12,
		queueCapacity: 16,
	})
	lowStatus := waitStatus("congested low 4:2:0", func(s protocol.SessionStatus) bool {
		return s.AdaptiveTier == "low" && s.Chroma == "4:2:0" && s.BitrateKbps <= 1200
	})
	if lowStatus.Encoder != "h264_nvenc" {
		t.Fatalf("congested low encoder = %q, want h264_nvenc", lowStatus.Encoder)
	}
	_, callsAfterLow := enc.snapshot()
	if callsAfterLow-callsAfterFast > 4 {
		t.Fatalf("excessive profile transitions during throttle: %d (before=%d after=%d)", callsAfterLow-callsAfterFast, callsAfterFast, callsAfterLow)
	}

	// Phase 3: Lift throttle -> climbs back to ultra 4:4:4.
	pipe.setProfile(impairmentProfile{
		oneWayDelay:   2 * time.Millisecond,
		kbpsCap:       0,
		queueDepth:    0,
		queueCapacity: 16,
	})
	waitStatus("recovered ultra 4:4:4", func(s protocol.SessionStatus) bool {
		return s.LinkState == "fast" && s.AdaptiveTier == "ultra" && s.Chroma == "4:4:4" && s.BitrateKbps >= 12000
	})

	// Phase 4: Live manual override to low caps bitrate even on fast link; switching back to auto restores ultra.
	if err := viewerSess.SendControl(ctx, protocol.ControlMessage{
		Type:           protocol.MessageTypeStreamSettings,
		StreamSettings: &protocol.StreamSettings{Quality: string(media.QualityLow)},
	}); err != nil {
		t.Fatalf("SendControl(low) error = %v", err)
	}
	waitStatus("manual low override on fast link", func(s protocol.SessionStatus) bool {
		return s.Quality == "low" && s.AdaptiveTier == "low" && s.BitrateKbps <= 2500 && s.Chroma == "4:2:0"
	})

	if err := viewerSess.SendControl(ctx, protocol.ControlMessage{
		Type:           protocol.MessageTypeStreamSettings,
		StreamSettings: &protocol.StreamSettings{Quality: string(media.QualityAuto)},
	}); err != nil {
		t.Fatalf("SendControl(auto) error = %v", err)
	}
	waitStatus("live switch back to auto ultra", func(s protocol.SessionStatus) bool {
		return s.Quality == "auto" && s.AdaptiveTier == "ultra" && s.Chroma == "4:4:4"
	})

	cancel()
	pipe.close()
	wg.Wait()
}
