package serve

import (
	"context"
	"io"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/transport"
)

func TestDaemonHandshakeNegotiatesNetworkFeedbackAndExcludesRaw(t *testing.T) {
	h264Daemon, err := NewDaemon(DaemonConfig{
		SocketPath: t.TempDir() + "/h264.sock",
		Codec:      media.CodecH264,
		OnSession:  func(context.Context, *ViewingSession) error { return nil },
	})
	if err != nil {
		t.Fatalf("NewDaemon(h264) error = %v", err)
	}
	target := &activeSession{keyFrameCh: make(chan struct{}, 1), upgradeCh: make(chan struct{}, 1)}

	withFB := h264Daemon.negotiateHello(protocol.ClientHello{
		Version:         protocol.Version,
		Codecs:          []string{"h264"},
		NetworkFeedback: true,
	}, target)
	if !withFB.NetworkFeedback {
		t.Fatalf("ServerHello.NetworkFeedback = false for h264 client with capability")
	}

	legacy := h264Daemon.negotiateHello(protocol.ClientHello{
		Version: protocol.Version,
		Codecs:  []string{"h264"},
	}, target)
	if legacy.NetworkFeedback {
		t.Fatalf("ServerHello.NetworkFeedback = true for legacy client without capability")
	}

	rawDaemon, err := NewDaemon(DaemonConfig{
		SocketPath: t.TempDir() + "/raw.sock",
		Codec:      media.CodecRaw,
		OnSession:  func(context.Context, *ViewingSession) error { return nil },
	})
	if err != nil {
		t.Fatalf("NewDaemon(raw) error = %v", err)
	}
	rawHello := rawDaemon.negotiateHello(protocol.ClientHello{
		Version:         protocol.Version,
		Codecs:          []string{"raw"},
		NetworkFeedback: true,
	}, target)
	if rawHello.NetworkFeedback {
		t.Fatalf("ServerHello.NetworkFeedback = true for raw codec, want false")
	}
}

func TestSessionAdaptiveHostRTTAndStalePreUpgradeEchoFiltering(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	adaptive := newSessionAdaptive(adaptiveSpec{
		codec:           media.CodecH264,
		feedbackEnabled: true,
		now:             func() time.Time { return now },
	})
	if adaptive == nil {
		t.Fatal("newSessionAdaptive(h264) = nil")
	}

	ts1 := adaptive.nextPacketTimestamp()
	now = now.Add(12 * time.Millisecond)
	snap1 := adaptive.observeFeedback(protocol.NetworkFeedback{
		EchoTimestampNs: int64(ts1),
		HoldTimeMs:      2.0,
		FramesReceived:  1,
	})
	if snap1.RTTMs != 10.0 || snap1.MinRTTMs != 10.0 {
		t.Fatalf("RTT/MinRTT = (%.2f, %.2f), want (10.0, 10.0)", snap1.RTTMs, snap1.MinRTTMs)
	}
	if snap1.LinkState != media.LinkStateFast {
		t.Fatalf("LinkState = %q, want fast", snap1.LinkState)
	}

	// Simulate SSH -> QUIC upgrade; stale echo from pre-upgrade ts1 must be ignored.
	now = now.Add(50 * time.Millisecond)
	adaptive.onTransportUpgrade()

	now = now.Add(100 * time.Millisecond)
	staleSnap := adaptive.observeFeedback(protocol.NetworkFeedback{
		EchoTimestampNs: int64(ts1),
		HoldTimeMs:      1.0,
		FramesReceived:  1,
	})
	if staleSnap.RTTMs != 0 {
		t.Fatalf("stale pre-upgrade feedback polluted RTTMs = %.2f, want 0", staleSnap.RTTMs)
	}

	// Post-upgrade packet on QUIC produces fresh 4ms RTT cold-start.
	ts2 := adaptive.nextPacketTimestamp()
	now = now.Add(4500 * time.Microsecond)
	snap2 := adaptive.observeFeedback(protocol.NetworkFeedback{
		EchoTimestampNs: int64(ts2),
		HoldTimeMs:      0.5,
		FramesReceived:  1,
	})
	if snap2.RTTMs != 4.0 || snap2.MinRTTMs != 4.0 {
		t.Fatalf("post-upgrade RTT/MinRTT = (%.2f, %.2f), want (4.0, 4.0)", snap2.RTTMs, snap2.MinRTTMs)
	}
	if snap2.LinkState != media.LinkStateFast || snap2.EstimatedKbps < 12000 {
		t.Fatalf("post-upgrade snapshot = %+v, want fast and >= 12000 kbps", snap2)
	}
}

func TestRawSessionSkipsBWEAndOmitsNetworkDiagnostics(t *testing.T) {
	if got := newSessionAdaptive(adaptiveSpec{codec: media.CodecRaw, feedbackEnabled: true}); got != nil {
		t.Fatalf("newSessionAdaptive(raw) = %+v, want nil", got)
	}

	sess := &statusTestSession{ctrlCh: make(chan protocol.ControlMessage, 8)}
	metrics := newPipelineMetrics()
	metrics.record(frameMetricSample{codec: "raw", sendDur: time.Millisecond})
	tracker := newSessionStatusTracker(sessionStatusSpec{
		sess:    sess,
		codec:   media.CodecRaw,
		enc:     media.NewRawEncoder(),
		metrics: metrics,
	})
	snap := tracker.snapshot()
	if snap.LinkState != "" || snap.AdaptiveTier != "" {
		t.Fatalf("raw status had link/tier = (%q, %q), want empty", snap.LinkState, snap.AdaptiveTier)
	}
	if snap.Pipeline == nil || snap.Pipeline.EstimatedKbps != 0 || snap.Pipeline.RTTMs != 0 || snap.Pipeline.MinRTTMs != 0 {
		t.Fatalf("raw pipeline had network fields: %+v", snap.Pipeline)
	}
}

type impairmentProfile struct {
	oneWayDelay   time.Duration
	kbpsCap       int
	dropEveryN    int
	queueDepth    int
	queueCapacity int
}

type impairedPipe struct {
	mu           sync.Mutex
	profile      impairmentProfile
	droppedTotal uint64
	sentCount    int
	nextFreeAt   time.Time

	hostToViewerVideo chan transport.VideoPacket
	hostToViewerCtrl  chan protocol.ControlMessage
	viewerToHostCtrl  chan protocol.ControlMessage
	closed            chan struct{}
	closeOnce         sync.Once
}

func newImpairedPipe(profile impairmentProfile) *impairedPipe {
	return &impairedPipe{
		profile:           profile,
		hostToViewerVideo: make(chan transport.VideoPacket, 64),
		hostToViewerCtrl:  make(chan protocol.ControlMessage, 64),
		viewerToHostCtrl:  make(chan protocol.ControlMessage, 64),
		closed:            make(chan struct{}),
	}
}

func (p *impairedPipe) setProfile(profile impairmentProfile) {
	p.mu.Lock()
	p.profile = profile
	p.nextFreeAt = time.Time{}
	p.mu.Unlock()
}

func (p *impairedPipe) close() {
	p.closeOnce.Do(func() { close(p.closed) })
}

func (p *impairedPipe) hostSession() *impairedHostSession {
	return &impairedHostSession{pipe: p}
}

func (p *impairedPipe) viewerSession() *impairedViewerSession {
	return &impairedViewerSession{pipe: p}
}

type impairedHostSession struct{ pipe *impairedPipe }

func (s *impairedHostSession) SendVideo(ctx context.Context, pkt transport.VideoPacket) error {
	s.pipe.mu.Lock()
	s.pipe.sentCount++
	prof := s.pipe.profile
	if prof.dropEveryN > 0 && s.pipe.sentCount%prof.dropEveryN == 0 {
		s.pipe.droppedTotal++
		s.pipe.mu.Unlock()
		return nil
	}
	now := time.Now()
	if s.pipe.nextFreeAt.Before(now) {
		s.pipe.nextFreeAt = now
	}
	var serialize time.Duration
	if prof.kbpsCap > 0 && len(pkt.Data) > 0 {
		bits := float64(len(pkt.Data) * 8)
		serialize = time.Duration(bits / (float64(prof.kbpsCap) * 1000.0) * float64(time.Second))
	}
	s.pipe.nextFreeAt = s.pipe.nextFreeAt.Add(serialize)
	deliverAt := s.pipe.nextFreeAt.Add(prof.oneWayDelay)
	s.pipe.mu.Unlock()

	go func() {
		wait := time.Until(deliverAt)
		if wait > 0 {
			timer := time.NewTimer(wait)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-s.pipe.closed:
				return
			}
		}
		select {
		case s.pipe.hostToViewerVideo <- pkt:
		case <-s.pipe.closed:
		}
	}()
	return ctx.Err()
}

func (s *impairedHostSession) RecvVideo(ctx context.Context) (transport.VideoPacket, error) {
	<-ctx.Done()
	return transport.VideoPacket{}, ctx.Err()
}

func (s *impairedHostSession) SendControl(ctx context.Context, msg protocol.ControlMessage) error {
	select {
	case s.pipe.hostToViewerCtrl <- msg:
		return nil
	case <-s.pipe.closed:
		return io.EOF
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *impairedHostSession) RecvControl(ctx context.Context) (protocol.ControlMessage, error) {
	select {
	case msg := <-s.pipe.viewerToHostCtrl:
		return msg, nil
	case <-s.pipe.closed:
		return protocol.ControlMessage{}, io.EOF
	case <-ctx.Done():
		return protocol.ControlMessage{}, ctx.Err()
	}
}

func (s *impairedHostSession) VideoSendStats() transport.VideoSendStats {
	s.pipe.mu.Lock()
	defer s.pipe.mu.Unlock()
	return transport.VideoSendStats{
		QueuedFrames:  s.pipe.profile.queueDepth,
		QueueCapacity: max(16, s.pipe.profile.queueCapacity),
		DroppedFrames: s.pipe.droppedTotal,
	}
}

func (s *impairedHostSession) Close() error {
	s.pipe.close()
	return nil
}

type impairedViewerSession struct{ pipe *impairedPipe }

func (s *impairedViewerSession) SendVideo(context.Context, transport.VideoPacket) error { return nil }

func (s *impairedViewerSession) RecvVideo(ctx context.Context) (transport.VideoPacket, error) {
	select {
	case pkt := <-s.pipe.hostToViewerVideo:
		return pkt, nil
	case <-s.pipe.closed:
		return transport.VideoPacket{}, io.EOF
	case <-ctx.Done():
		return transport.VideoPacket{}, ctx.Err()
	}
}

func (s *impairedViewerSession) SendControl(ctx context.Context, msg protocol.ControlMessage) error {
	s.pipe.mu.Lock()
	delay := s.pipe.profile.oneWayDelay
	s.pipe.mu.Unlock()
	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-s.pipe.closed:
			return io.EOF
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	select {
	case s.pipe.viewerToHostCtrl <- msg:
		return nil
	case <-s.pipe.closed:
		return io.EOF
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *impairedViewerSession) RecvControl(ctx context.Context) (protocol.ControlMessage, error) {
	select {
	case msg := <-s.pipe.hostToViewerCtrl:
		return msg, nil
	case <-s.pipe.closed:
		return protocol.ControlMessage{}, io.EOF
	case <-ctx.Done():
		return protocol.ControlMessage{}, ctx.Err()
	}
}

func (s *impairedViewerSession) Close() error {
	s.pipe.close()
	return nil
}

type sizedStubH264Encoder struct {
	packetBytes int
}

func (e *sizedStubH264Encoder) Encode(frame *media.Frame) (*media.EncodedPacket, error) {
	return &media.EncodedPacket{
		Codec:     media.CodecH264,
		Data:      make([]byte, e.packetBytes),
		Timestamp: frame.Timestamp,
		KeyFrame:  true,
	}, nil
}

func (e *sizedStubH264Encoder) Close() error { return nil }

func waitForStatusMatch(
	t *testing.T,
	ctx context.Context,
	sess transport.Session,
	match func(protocol.SessionStatus) bool,
) protocol.SessionStatus {
	t.Helper()
	var last protocol.SessionStatus
	for {
		msg, err := sess.RecvControl(ctx)
		if err != nil {
			t.Fatalf("waiting for matching SessionStatus failed (%v); last=%+v", err, last)
		}
		if msg.Type == protocol.MessageTypeSessionStatus && msg.SessionStatus != nil {
			last = *msg.SessionStatus
			if match(last) {
				return last
			}
		}
	}
}

func TestEndToEndImpairedTransportFeedbackBWEUpgradeAndSessionStatus(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	pipe := newImpairedPipe(impairmentProfile{oneWayDelay: 2 * time.Millisecond, kbpsCap: 25000})
	defer pipe.close()
	hostSess := pipe.hostSession()
	viewerSess := pipe.viewerSession()

	adaptive := newSessionAdaptive(adaptiveSpec{
		codec:           media.CodecH264,
		feedbackEnabled: true,
	})
	metrics := newPipelineMetrics()
	enc := &sizedStubH264Encoder{packetBytes: 24 * 1024}
	status := newSessionStatusTracker(sessionStatusSpec{
		sess:            hostSess,
		codec:           media.CodecH264,
		enc:             enc,
		metrics:         metrics,
		adaptive:        adaptive,
		metricsInterval: 40 * time.Millisecond,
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
			statusInterval:    40 * time.Millisecond,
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

	// Viewer feedback loop echoing received packets back over the impaired control channel.
	wg.Go(func() {
		var (
			hasPrev    bool
			prevSendTS time.Duration
			prevRecvAt time.Time
		)
		for {
			pkt, err := viewerSess.RecvVideo(ctx)
			if err != nil {
				return
			}
			now := time.Now()
			fb := protocol.NetworkFeedback{
				EchoTimestampNs: int64(pkt.Timestamp),
				BytesReceived:   uint64(len(pkt.Data)),
				FramesReceived:  1,
			}
			if hasPrev && pkt.Timestamp > prevSendTS {
				sendD := pkt.Timestamp - prevSendTS
				recvD := now.Sub(prevRecvAt)
				if sendD <= 500*time.Millisecond && recvD > 0 {
					fb.SendDeltaMs = math.Round(float64(sendD)/float64(time.Millisecond)*100) / 100
					fb.RecvDeltaMs = math.Round(float64(recvD)/float64(time.Millisecond)*100) / 100
					fb.WindowMs = fb.RecvDeltaMs
				}
			}
			hasPrev = true
			prevSendTS = pkt.Timestamp
			prevRecvAt = now
			_ = viewerSess.SendControl(ctx, protocol.ControlMessage{
				Type:            protocol.MessageTypeNetworkFeedback,
				NetworkFeedback: &fb,
			})
		}
	})

	// Feed continuous frames in background.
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

	// Phase 1: Fast link -> SessionStatus reports fast, RTT > 0, EstimatedKbps >= 12000.
	fastStatus := waitForStatusMatch(t, ctx, viewerSess, func(s protocol.SessionStatus) bool {
		return s.LinkState == string(media.LinkStateFast) &&
			s.Pipeline != nil && s.Pipeline.EstimatedKbps >= 12000 && s.Pipeline.RTTMs > 0 && s.Pipeline.MinRTTMs > 0
	})
	if fastStatus.Pipeline.RTTMs >= 40 {
		t.Fatalf("fast link RTTMs = %.2f, want low RTT", fastStatus.Pipeline.RTTMs)
	}

	// Phase 2: Severe impairment (low bandwidth + high RTT + drops) -> SessionStatus converges to congested.
	pipe.setProfile(impairmentProfile{
		oneWayDelay:   50 * time.Millisecond,
		kbpsCap:       1500,
		dropEveryN:    2,
		queueDepth:    14,
		queueCapacity: 16,
	})
	congestedStatus := waitForStatusMatch(t, ctx, viewerSess, func(s protocol.SessionStatus) bool {
		return s.LinkState == string(media.LinkStateCongested) &&
			s.Pipeline != nil && s.Pipeline.EstimatedKbps < fastStatus.Pipeline.EstimatedKbps/2
	})
	if congestedStatus.Pipeline.EstimatedKbps >= fastStatus.Pipeline.EstimatedKbps/2 {
		t.Fatalf("congested EstimatedKbps = %d did not drop from %d", congestedStatus.Pipeline.EstimatedKbps, fastStatus.Pipeline.EstimatedKbps)
	}

	// Phase 3: SSH -> QUIC upgrade onto fast low-RTT path resets BWE cleanly.
	pipe.setProfile(impairmentProfile{oneWayDelay: 2 * time.Millisecond, kbpsCap: 25000})
	upgrades <- struct{}{}
	recoveredStatus := waitForStatusMatch(t, ctx, viewerSess, func(s protocol.SessionStatus) bool {
		return s.LinkState == string(media.LinkStateFast) &&
			s.Pipeline != nil && s.Pipeline.EstimatedKbps >= 12000 && s.Pipeline.MinRTTMs > 0 && s.Pipeline.MinRTTMs < 20
	})
	if recoveredStatus.LinkState != string(media.LinkStateFast) {
		t.Fatalf("post-upgrade LinkState = %q, want fast", recoveredStatus.LinkState)
	}

	stopFrames()
	cancel()
	pipe.close()
	wg.Wait()
}

func TestEndToEndLegacyPeerFallbackWithoutNetworkFeedback(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()

	pipe := newImpairedPipe(impairmentProfile{
		oneWayDelay:   2 * time.Millisecond,
		dropEveryN:    1,
		queueDepth:    14,
		queueCapacity: 16,
	})
	defer pipe.close()
	hostSess := pipe.hostSession()
	viewerSess := pipe.viewerSession()

	adaptive := newSessionAdaptive(adaptiveSpec{
		codec:           media.CodecH264,
		feedbackEnabled: false,
	})
	metrics := newPipelineMetrics()
	enc := &sizedStubH264Encoder{packetBytes: 4096}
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

	frames := make(chan chrome.CapturedFrame, 16)
	var wg sync.WaitGroup
	wg.Go(func() {
		_ = pumpCapturedFrames(ctx, framePump{
			sess:           hostSess,
			frames:         frames,
			enc:            enc,
			metrics:        metrics,
			adaptive:       adaptive,
			statusInterval: 30 * time.Millisecond,
			onStatusCheck:  status.emitIfChanged,
		})
	})

	// Feed frames with zero viewer feedback (legacy viewer).
	frameCtx, stopFrames := context.WithCancel(ctx)
	wg.Go(func() {
		rgba := make([]byte, 16)
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-frameCtx.Done():
				return
			case <-ticker.C:
				select {
				case frames <- chrome.CapturedFrame{Width: 640, Height: 360, Data: rgba}:
				default:
				}
			}
		}
	})

	congested := waitForStatusMatch(t, ctx, viewerSess, func(s protocol.SessionStatus) bool {
		return s.LinkState == string(media.LinkStateCongested) && s.Pipeline != nil && s.Pipeline.EstimatedKbps > 0
	})
	if congested.Pipeline.RTTMs != 0 {
		t.Fatalf("legacy fallback RTTMs = %.2f, want 0", congested.Pipeline.RTTMs)
	}

	// Lift drops/queue saturation -> legacy fallback recovers to normal.
	pipe.setProfile(impairmentProfile{oneWayDelay: 2 * time.Millisecond, queueDepth: 0, queueCapacity: 16})
	waitForStatusMatch(t, ctx, viewerSess, func(s protocol.SessionStatus) bool {
		return s.LinkState == string(media.LinkStateNormal)
	})

	stopFrames()
	cancel()
	pipe.close()
	wg.Wait()
}
