package serve

import (
	"context"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/transport"
)

type spyCapturePacer struct {
	mu    sync.Mutex
	calls []chrome.CapturePacing
}

func (s *spyCapturePacer) SetCapturePacing(p chrome.CapturePacing) {
	s.mu.Lock()
	s.calls = append(s.calls, p)
	s.mu.Unlock()
}

func (s *spyCapturePacer) snapshot() []chrome.CapturePacing {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

func TestFastLoopPacingStepsDownImmediatelyOnOveruseAndRecoversPromptly(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	spy := &spyCapturePacer{}
	adaptive := newSessionAdaptive(adaptiveSpec{
		codec: media.CodecH264,
		now:   func() time.Time { return now },
	})
	adaptive.setCaptureDiagnostics(captureDiagnostics{format: "png"})

	ctrl := newFastLoopController(fastLoopConfig{
		pacer:    spy,
		adaptive: adaptive,
		now:      func() time.Time { return now },
	})
	adaptive.addSnapshotListener(ctrl.onBWESnapshot)
	adaptive.addUpgradeListener(ctrl.onTransportUpgrade)

	// Initial healthy state: 30fps, 1.0 scale, preserves existing CaptureFormat.
	assertAdaptiveCaptureDiag(t, adaptive, "png", 30, 1.0)

	// Immediate queueing-delay overuse on moderate bandwidth -> 20fps, boost off, scale stays 1.0.
	ctrl.onBWESnapshot(media.BWESnapshot{
		LinkState:     media.LinkStateCongested,
		Overusing:     true,
		EstimatedKbps: 3500,
	})
	calls := spy.snapshot()
	if len(calls) != 1 {
		t.Fatalf("pacing calls after overuse = %d, want 1", len(calls))
	}
	if calls[0].MinFrameInterval != 50*time.Millisecond || calls[0].AllowInteractBoost || calls[0].MotionScale != 1.0 {
		t.Fatalf("overuse pacing = %+v, want 50ms/no-boost/1.0", calls[0])
	}
	assertAdaptiveCaptureDiag(t, adaptive, "png", 20, 1.0)

	// Sustained mild congestion past deepCongestHold -> steps down to 15fps without motion scaling.
	now = now.Add(600 * time.Millisecond)
	ctrl.onBWESnapshot(media.BWESnapshot{
		LinkState:     media.LinkStateCongested,
		Overusing:     true,
		EstimatedKbps: 3200,
	})
	calls = spy.snapshot()
	if len(calls) != 2 {
		t.Fatalf("pacing calls after deep congestion = %d, want 2", len(calls))
	}
	if calls[1].MinFrameInterval != 67*time.Millisecond || calls[1].AllowInteractBoost || calls[1].MotionScale != 1.0 {
		t.Fatalf("deep congestion pacing = %+v, want 67ms/no-boost/1.0", calls[1])
	}
	assertAdaptiveCaptureDiag(t, adaptive, "png", 15, 1.0)

	// Link recovers to fast -> immediately restores 30fps + boost + 1.0 scale.
	now = now.Add(100 * time.Millisecond)
	ctrl.onBWESnapshot(media.BWESnapshot{
		LinkState:     media.LinkStateFast,
		Overusing:     false,
		EstimatedKbps: 14000,
	})
	calls = spy.snapshot()
	if len(calls) != 3 {
		t.Fatalf("pacing calls after fast recovery = %d, want 3", len(calls))
	}
	if calls[2].MinFrameInterval != 33*time.Millisecond || !calls[2].AllowInteractBoost || calls[2].MotionScale != 1.0 {
		t.Fatalf("recovered pacing = %+v, want 33ms/boost/1.0", calls[2])
	}
	assertAdaptiveCaptureDiag(t, adaptive, "png", 30, 1.0)
}

func TestFastLoopSustainedSevereCongestionScalesMotionBoundsAndRecoversOnNormalAndUpgrade(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	spy := &spyCapturePacer{}
	adaptive := newSessionAdaptive(adaptiveSpec{
		codec: media.CodecH264,
		now:   func() time.Time { return now },
	})
	ctrl := newFastLoopController(fastLoopConfig{
		pacer:    spy,
		adaptive: adaptive,
		now:      func() time.Time { return now },
	})

	severe := media.BWESnapshot{
		LinkState:     media.LinkStateCongested,
		Overusing:     true,
		EstimatedKbps: 900,
	}

	// T=0: severe congestion drops FPS to 15 immediately, but keeps MotionScale at 1.0 during hold.
	ctrl.onBWESnapshot(severe)
	assertLastPacing(t, spy, chrome.CapturePacing{
		MinFrameInterval:   67 * time.Millisecond,
		AllowInteractBoost: false,
		MotionScale:        1.0,
		IdleSettleDelay:    fastLoopCongestedSettleDelay,
	})

	// T=1.0s: still below step1 hold (1.5s) -> no scale change yet.
	now = now.Add(1 * time.Second)
	ctrl.onBWESnapshot(severe)
	if len(spy.snapshot()) != 1 {
		t.Fatalf("unexpected scaling before hold elapsed: %+v", spy.snapshot())
	}

	// T=1.6s: sustained severe congestion past step1 hold -> MotionScale 0.75.
	now = now.Add(600 * time.Millisecond)
	ctrl.onBWESnapshot(severe)
	assertLastPacing(t, spy, chrome.CapturePacing{
		MinFrameInterval:   67 * time.Millisecond,
		AllowInteractBoost: false,
		MotionScale:        0.75,
		IdleSettleDelay:    fastLoopCongestedSettleDelay,
	})
	assertAdaptiveCaptureDiag(t, adaptive, "", 15, 0.75)

	// T=3.1s: sustained severe congestion past step2 hold -> MotionScale 0.50.
	now = now.Add(1500 * time.Millisecond)
	ctrl.onBWESnapshot(severe)
	assertLastPacing(t, spy, chrome.CapturePacing{
		MinFrameInterval:   67 * time.Millisecond,
		AllowInteractBoost: false,
		MotionScale:        0.5,
		IdleSettleDelay:    fastLoopCongestedSettleDelay,
	})
	assertAdaptiveCaptureDiag(t, adaptive, "", 15, 0.5)

	// Normal link recovery: FPS recovers after 300ms hold, scale restores after 1000ms hold.
	normal := media.BWESnapshot{
		LinkState:     media.LinkStateNormal,
		Overusing:     false,
		EstimatedKbps: 5000,
	}
	now = now.Add(100 * time.Millisecond)
	ctrl.onBWESnapshot(normal)
	now = now.Add(350 * time.Millisecond)
	ctrl.onBWESnapshot(normal)
	assertLastPacing(t, spy, chrome.CapturePacing{
		MinFrameInterval:   33 * time.Millisecond,
		AllowInteractBoost: true,
		MotionScale:        0.5,
		IdleSettleDelay:    fastLoopNormalSettleDelay,
	})

	now = now.Add(700 * time.Millisecond)
	ctrl.onBWESnapshot(normal)
	assertLastPacing(t, spy, chrome.CapturePacing{
		MinFrameInterval:   33 * time.Millisecond,
		AllowInteractBoost: true,
		MotionScale:        1.0,
		IdleSettleDelay:    fastLoopNormalSettleDelay,
	})
	assertAdaptiveCaptureDiag(t, adaptive, "", 30, 1.0)

	// Re-enter 0.75 scale, then trigger transport upgrade -> immediate full restoration.
	now = now.Add(100 * time.Millisecond)
	ctrl.onBWESnapshot(severe)
	now = now.Add(1600 * time.Millisecond)
	ctrl.onBWESnapshot(severe)
	assertAdaptiveCaptureDiag(t, adaptive, "", 15, 0.75)

	ctrl.onTransportUpgrade()
	assertLastPacing(t, spy, chrome.CapturePacing{
		MinFrameInterval:   33 * time.Millisecond,
		AllowInteractBoost: true,
		MotionScale:        1.0,
	})
	assertAdaptiveCaptureDiag(t, adaptive, "", 30, 1.0)
}

func assertLastPacing(t *testing.T, spy *spyCapturePacer, want chrome.CapturePacing) {
	t.Helper()
	calls := spy.snapshot()
	if len(calls) == 0 {
		t.Fatalf("no pacing calls recorded, want %+v", want)
	}
	got := calls[len(calls)-1]
	if got != want {
		t.Fatalf("last pacing = %+v, want %+v", got, want)
	}
}

func assertAdaptiveCaptureDiag(t *testing.T, adaptive *sessionAdaptive, wantFormat string, wantFPS int, wantScale float64) {
	t.Helper()
	status := protocol.SessionStatus{Pipeline: &protocol.PipelineMetrics{}}
	adaptive.applyDiagnostics(&status)
	if status.Pipeline.CaptureFormat != wantFormat || status.Pipeline.TargetFPS != wantFPS || status.Pipeline.MotionScale != wantScale {
		t.Fatalf("capture diagnostics = (format=%q fps=%d scale=%.2f), want (%q %d %.2f)",
			status.Pipeline.CaptureFormat, status.Pipeline.TargetFPS, status.Pipeline.MotionScale,
			wantFormat, wantFPS, wantScale)
	}
}

type restartTrackingH264Encoder struct {
	mu          sync.Mutex
	packetBytes int
	width       int
	height      int
	bitrateKbps int
	restarts    atomic.Uint64
	dimRestarts atomic.Uint64
}

func (e *restartTrackingH264Encoder) Encode(frame *media.Frame) (*media.EncodedPacket, error) {
	e.mu.Lock()
	if e.width != 0 && (e.width != frame.Width || e.height != frame.Height) {
		e.restarts.Add(1)
		e.dimRestarts.Add(1)
	}
	e.width = frame.Width
	e.height = frame.Height
	bytes := e.packetBytes
	e.mu.Unlock()
	return &media.EncodedPacket{
		Codec:     media.CodecH264,
		Data:      make([]byte, bytes),
		Timestamp: frame.Timestamp,
		KeyFrame:  false,
	}, nil
}

func (e *restartTrackingH264Encoder) SetBitrate(kbps int) {
	e.mu.Lock()
	if e.bitrateKbps != 0 && e.bitrateKbps != kbps {
		e.restarts.Add(1)
	}
	e.bitrateKbps = kbps
	e.mu.Unlock()
}

func (e *restartTrackingH264Encoder) RequestKeyFrame()     { e.restarts.Add(1) }
func (e *restartTrackingH264Encoder) RestartCount() uint64 { return e.restarts.Load() }
func (e *restartTrackingH264Encoder) Close() error         { return nil }

func startViewerFeedbackRelay(ctx context.Context, viewerSess transport.Session) {
	var (
		hasPrev    bool
		prevSendTS time.Duration
		prevRecvAt time.Time
		lastEmitAt time.Time
		winBytes   uint64
		winFrames  uint32
	)
	for {
		pkt, err := viewerSess.RecvVideo(ctx)
		if err != nil {
			return
		}
		now := time.Now()
		winBytes += uint64(len(pkt.Data))
		winFrames++

		var sendDeltaMs, recvDeltaMs float64
		if hasPrev && pkt.Timestamp > prevSendTS {
			sendD := pkt.Timestamp - prevSendTS
			recvD := now.Sub(prevRecvAt)
			if sendD <= 500*time.Millisecond && recvD > 0 {
				sendDeltaMs = math.Round(float64(sendD)/float64(time.Millisecond)*100) / 100
				recvDeltaMs = math.Round(float64(recvD)/float64(time.Millisecond)*100) / 100
			}
		}
		hasPrev = true
		prevSendTS = pkt.Timestamp
		prevRecvAt = now

		if !lastEmitAt.IsZero() && now.Sub(lastEmitAt) < 80*time.Millisecond {
			continue
		}
		var windowMs float64
		if !lastEmitAt.IsZero() {
			windowMs = math.Round(float64(now.Sub(lastEmitAt))/float64(time.Millisecond)*100) / 100
		}
		lastEmitAt = now
		fb := protocol.NetworkFeedback{
			EchoTimestampNs: int64(pkt.Timestamp),
			BytesReceived:   winBytes,
			FramesReceived:  winFrames,
			WindowMs:        windowMs,
			SendDeltaMs:     sendDeltaMs,
			RecvDeltaMs:     recvDeltaMs,
		}
		winBytes = 0
		winFrames = 0
		_ = viewerSess.SendControl(ctx, protocol.ControlMessage{
			Type:            protocol.MessageTypeNetworkFeedback,
			NetworkFeedback: &fb,
		})
	}
}

func TestFastLoopImpairedTransportThrottlingZeroEncoderRestarts(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	pipe := newImpairedPipe(impairmentProfile{oneWayDelay: 2 * time.Millisecond, kbpsCap: 25000})
	defer pipe.close()
	hostSess := pipe.hostSession()
	viewerSess := pipe.viewerSession()

	enc := &restartTrackingH264Encoder{packetBytes: 12 * 1024, bitrateKbps: 3000}
	bitrateCtrl := newSessionBitrateController(enc, bitrateInit{width: 1280, height: 720, quality: media.QualityBalanced})
	spy := &spyCapturePacer{}
	adaptive := newSessionAdaptive(adaptiveSpec{
		codec: media.CodecH264,
	})
	fastLoop := newFastLoopController(fastLoopConfig{
		pacer:           spy,
		adaptive:        adaptive,
		deepCongestHold: 120 * time.Millisecond,
		scaleStep1Hold:  5 * time.Second,
		fpsRecoverHold:  80 * time.Millisecond,
	})
	adaptive.addSnapshotListener(fastLoop.onBWESnapshot)
	adaptive.addUpgradeListener(fastLoop.onTransportUpgrade)

	metrics := newPipelineMetrics()
	status := newSessionStatusTracker(sessionStatusSpec{
		sess:            hostSess,
		codec:           media.CodecH264,
		enc:             enc,
		bitrateCtrl:     bitrateCtrl,
		metrics:         metrics,
		adaptive:        adaptive,
		metricsInterval: 30 * time.Millisecond,
	})
	if err := status.emitInitial(ctx); err != nil {
		t.Fatalf("emitInitial() error = %v", err)
	}

	frames := make(chan chrome.CapturedFrame, 32)
	var wg sync.WaitGroup
	wg.Go(func() {
		_ = pumpCapturedFrames(ctx, framePump{
			sess:           hostSess,
			frames:         frames,
			enc:            enc,
			bitrateCtrl:    bitrateCtrl,
			metrics:        metrics,
			adaptive:       adaptive,
			statusInterval: 30 * time.Millisecond,
			onStatusCheck:  status.emitIfChanged,
		})
	})
	handler := controlHandler{status: status, adaptive: adaptive}
	wg.Go(func() {
		for {
			msg, err := hostSess.RecvControl(ctx)
			if err != nil {
				return
			}
			_ = handler.handle(ctx, msg)
		}
	})
	wg.Go(func() { startViewerFeedbackRelay(ctx, viewerSess) })

	frameCtx, stopFrames := context.WithCancel(ctx)
	wg.Go(func() {
		rgba := make([]byte, 16)
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-frameCtx.Done():
				return
			case <-ticker.C:
				select {
				case frames <- chrome.CapturedFrame{Width: 1280, Height: 720, Data: rgba, CapturedAt: time.Now()}:
				default:
				}
			}
		}
	})

	// Phase 1: Healthy fast link -> 30fps, 1.0 scale, 0 encoder restarts.
	waitForStatusMatch(t, ctx, viewerSess, func(s protocol.SessionStatus) bool {
		return s.LinkState == string(media.LinkStateFast) &&
			s.Pipeline != nil && s.Pipeline.TargetFPS == 30 && s.Pipeline.MotionScale == 1.0
	})

	// Phase 2: Queueing-delay overuse (no packet drops) -> fast-loop reduces FPS with ZERO encoder restarts.
	pipe.setProfile(impairmentProfile{
		oneWayDelay:   45 * time.Millisecond,
		kbpsCap:       3500,
		queueDepth:    0,
		queueCapacity: 16,
	})
	throttled := waitForStatusMatch(t, ctx, viewerSess, func(s protocol.SessionStatus) bool {
		return s.LinkState == string(media.LinkStateCongested) &&
			s.Pipeline != nil && s.Pipeline.TargetFPS > 0 && s.Pipeline.TargetFPS <= 20
	})
	if throttled.Pipeline.MotionScale != 1.0 {
		t.Fatalf("transient overuse MotionScale = %.2f, want 1.0", throttled.Pipeline.MotionScale)
	}
	if gotRestarts := enc.RestartCount(); gotRestarts != 0 {
		t.Fatalf("encoder restarts during fast-loop pacing throttle = %d, want 0", gotRestarts)
	}

	// Phase 3: Link recovery -> promptly restores 30fps with ZERO encoder restarts.
	pipe.setProfile(impairmentProfile{oneWayDelay: 2 * time.Millisecond, kbpsCap: 25000})
	recovered := waitForStatusMatch(t, ctx, viewerSess, func(s protocol.SessionStatus) bool {
		return s.LinkState != "" && s.LinkState != string(media.LinkStateCongested) &&
			s.Pipeline != nil && s.Pipeline.TargetFPS == 30 && s.Pipeline.MotionScale == 1.0
	})
	if recovered.Pipeline.TargetFPS != 30 {
		t.Fatalf("recovered TargetFPS = %d, want 30", recovered.Pipeline.TargetFPS)
	}
	if gotRestarts := enc.RestartCount(); gotRestarts != 0 {
		t.Fatalf("encoder restarts after fast-loop recovery = %d, want 0", gotRestarts)
	}
	wantSettle := fastLoopNormalSettleDelay
	if recovered.LinkState == string(media.LinkStateFast) {
		wantSettle = 0
	}
	assertLastPacing(t, spy, chrome.CapturePacing{
		MinFrameInterval:   33 * time.Millisecond,
		AllowInteractBoost: true,
		MotionScale:        1.0,
		IdleSettleDelay:    wantSettle,
	})

	stopFrames()
	cancel()
	pipe.close()
	wg.Wait()
}

func TestFastLoopImpairedTransportSevereCongestionMotionScaleAndRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	pipe := newImpairedPipe(impairmentProfile{
		oneWayDelay:   55 * time.Millisecond,
		kbpsCap:       900,
		queueDepth:    14,
		queueCapacity: 16,
	})
	defer pipe.close()
	hostSess := pipe.hostSession()
	viewerSess := pipe.viewerSession()

	enc := &restartTrackingH264Encoder{packetBytes: 8 * 1024}
	spy := &spyCapturePacer{}
	adaptive := newSessionAdaptive(adaptiveSpec{
		codec:  media.CodecH264,
		width:  1280,
		height: 720,
	})
	fastLoop := newFastLoopController(fastLoopConfig{
		pacer:            spy,
		adaptive:         adaptive,
		deepCongestHold:  60 * time.Millisecond,
		scaleStep1Hold:   120 * time.Millisecond,
		scaleStep2Hold:   240 * time.Millisecond,
		fpsRecoverHold:   60 * time.Millisecond,
		scaleRecoverHold: 100 * time.Millisecond,
	})
	adaptive.addSnapshotListener(fastLoop.onBWESnapshot)
	adaptive.addUpgradeListener(fastLoop.onTransportUpgrade)

	metrics := newPipelineMetrics()
	status := newSessionStatusTracker(sessionStatusSpec{
		sess:            hostSess,
		codec:           media.CodecH264,
		enc:             enc,
		metrics:         metrics,
		adaptive:        adaptive,
		metricsInterval: 30 * time.Millisecond,
	})
	if err := status.emitInitial(ctx); err != nil {
		t.Fatalf("emitInitial() error = %v", err)
	}

	frames := make(chan chrome.CapturedFrame, 32)
	upgrades := make(chan struct{}, 1)
	var wg sync.WaitGroup
	wg.Go(func() {
		_ = pumpCapturedFrames(ctx, framePump{
			sess:              hostSess,
			frames:            frames,
			enc:               enc,
			metrics:           metrics,
			adaptive:          adaptive,
			transportUpgrades: upgrades,
			statusInterval:    30 * time.Millisecond,
			onStatusCheck:     status.emitIfChanged,
		})
	})
	handler := controlHandler{status: status, adaptive: adaptive}
	wg.Go(func() {
		for {
			msg, err := hostSess.RecvControl(ctx)
			if err != nil {
				return
			}
			_ = handler.handle(ctx, msg)
		}
	})
	wg.Go(func() { startViewerFeedbackRelay(ctx, viewerSess) })

	// Emit real changing dimensions matching the active MotionScale (1.0 -> 0.75 -> 0.50 -> 1.0).
	var sawScaledDims atomic.Bool
	frameCtx, stopFrames := context.WithCancel(ctx)
	wg.Go(func() {
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		rgba := make([]byte, 16)
		for {
			select {
			case <-frameCtx.Done():
				return
			case <-ticker.C:
				scale := 1.0
				if calls := spy.snapshot(); len(calls) > 0 && calls[len(calls)-1].MotionScale > 0 {
					scale = calls[len(calls)-1].MotionScale
				}
				w := int(math.Round(1280 * scale))
				h := int(math.Round(720 * scale))
				scaled := scale < 1.0
				if scaled {
					sawScaledDims.Store(true)
				}
				select {
				case frames <- chrome.CapturedFrame{
					Width:        w,
					Height:       h,
					Data:         rgba,
					MotionScaled: scaled,
					CapturedAt:   time.Now(),
				}:
				default:
				}
			}
		}
	})

	scaled := waitForStatusMatch(t, ctx, viewerSess, func(s protocol.SessionStatus) bool {
		return s.LinkState == string(media.LinkStateCongested) &&
			s.Pipeline != nil && s.Pipeline.TargetFPS == 15 && s.Pipeline.MotionScale > 0 && s.Pipeline.MotionScale <= 0.5
	})
	if scaled.Pipeline.MotionScale != 0.5 {
		t.Fatalf("severe congestion MotionScale = %.2f, want 0.50", scaled.Pipeline.MotionScale)
	}

	pipe.setProfile(impairmentProfile{oneWayDelay: 2 * time.Millisecond, kbpsCap: 25000})
	upgrades <- struct{}{}
	restored := waitForStatusMatch(t, ctx, viewerSess, func(s protocol.SessionStatus) bool {
		return s.LinkState != "" && s.LinkState != string(media.LinkStateCongested) &&
			s.Pipeline != nil && s.Pipeline.TargetFPS == 30 && s.Pipeline.MotionScale == 1.0
	})
	if restored.Pipeline.MotionScale != 1.0 || restored.Pipeline.TargetFPS != 30 {
		t.Fatalf("restored status = %+v, want 30fps and 1.0 scale", restored.Pipeline)
	}
	if !sawScaledDims.Load() {
		t.Fatal("test producer never emitted downscaled motion frame dimensions")
	}
	if gotDimRestarts := enc.dimRestarts.Load(); gotDimRestarts != 0 {
		t.Fatalf("dimension-mismatch encoder restarts across 1.0->0.75->0.50->1.0 motion scaling = %d, want 0", gotDimRestarts)
	}
	if gotRestarts := enc.RestartCount(); gotRestarts != 0 {
		t.Fatalf("encoder restarts across impaired 1.0->0.75->0.50->1.0 motion scaling = %d, want 0", gotRestarts)
	}

	stopFrames()
	cancel()
	pipe.close()
	wg.Wait()
}

func TestPrepareSessionStreamExcludesFastLoopForLocalRaw(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	d, err := NewDaemon(DaemonConfig{
		SocketPath: t.TempDir() + "/raw.sock",
		Codec:      media.CodecRaw,
		OnSession:  func(context.Context, *ViewingSession) error { return nil },
	})
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}
	sess := &statusTestSession{ctrlCh: make(chan protocol.ControlMessage, 8)}
	vs := &ViewingSession{
		ClientHello: protocol.ClientHello{
			Version:  protocol.Version,
			Viewport: protocol.Viewport{Width: 640, Height: 480},
			Codecs:   []string{"raw"},
		},
		ServerHello: protocol.ServerHello{
			Version: protocol.Version,
			Codec:   string(media.CodecRaw),
		},
		Session: sess,
	}

	stream, err := d.prepareSessionStream(ctx, vs, nil, nil)
	if err != nil {
		t.Fatalf("prepareSessionStream(raw) error = %v", err)
	}
	defer func() { _ = stream.enc.Close() }()

	if stream.adaptive != nil {
		t.Fatalf("raw stream.adaptive = %+v, want nil", stream.adaptive)
	}
	snap := stream.status.snapshot()
	if snap.Pipeline != nil && (snap.Pipeline.TargetFPS != 0 || snap.Pipeline.MotionScale != 0) {
		t.Fatalf("raw session reported fast-loop diagnostics: %+v", snap.Pipeline)
	}
}
