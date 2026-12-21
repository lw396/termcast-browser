package serve

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/transport"
)

func TestSessionStatusTracksAttachFallbackAdaptiveBitrateAndStreamSettings(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	var clockMu sync.Mutex
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	readClock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	enc := &statusTestEncoder{
		activeEnc:   "h264_vaapi",
		bitrateKbps: media.ViewportBaseBitrateKbpsForQuality(1280, 720, media.QualityBalanced),
	}
	sess := &statusTestSession{
		queueCap: 4,
		ctrlCh:   make(chan protocol.ControlMessage, 32),
	}
	ctrl := media.NewBitrateController(media.BitrateConfig{
		Quality:           media.QualityBalanced,
		CongestionSamples: 2,
		StepDownCooldown:  time.Second,
		Now:               readClock,
	}, 1280, 720)

	tracker := newSessionStatusTracker(sessionStatusSpec{
		sess:         sess,
		codec:        media.CodecH264,
		enc:          enc,
		bitrateCtrl:  ctrl,
		quality:      media.QualityBalanced,
		cdpProxyAddr: "127.0.0.1:9222",
		profileDir:   "/tmp/profile",
	})

	if err := tracker.emitInitial(ctx); err != nil {
		t.Fatalf("emitInitial() error = %v", err)
	}
	first := recvStatusMessage(t, sess.ctrlCh)
	if first.Codec != "h264" || first.Encoder != "h264_vaapi" || first.Chroma != "4:2:0" || first.BitrateKbps != 2500 ||
		first.Quality != "balanced" || first.CDPProxyAddr != "127.0.0.1:9222" || first.ProfileDir != "/tmp/profile" {
		t.Fatalf("initial session_status = %+v", first)
	}

	frames := make(chan chrome.CapturedFrame, 16)
	done := make(chan error, 1)
	go func() {
		done <- pumpCapturedFrames(ctx, framePump{
			sess:          sess,
			frames:        frames,
			enc:           enc,
			bitrateCtrl:   ctrl,
			onStatusCheck: tracker.emitIfChanged,
		})
	}()

	rgba := make([]byte, 1280*720*4)

	// Simulate HW -> SW encoder fallback during frame encoding: must emit updated encoder name.
	enc.fallbackOnNextEncode("libx264")
	frames <- chrome.CapturedFrame{Width: 1280, Height: 720, Data: rgba}
	fallbackStatus := recvStatusMessage(t, sess.ctrlCh)
	if fallbackStatus.Encoder != "libx264" || fallbackStatus.Chroma != "4:4:4" || fallbackStatus.BitrateKbps != 2500 {
		t.Fatalf("fallback session_status = %+v, want encoder=libx264 chroma=4:4:4 bitrate=2500", fallbackStatus)
	}

	// Sustained congestion steps adaptive bitrate down: must emit updated bitrate_kbps.
	for range 2 {
		sess.setCongested(3, true)
		advanceClock(1500 * time.Millisecond)
		frames <- chrome.CapturedFrame{Width: 1280, Height: 720, Data: rgba}
	}
	congestedStatus := recvStatusMessage(t, sess.ctrlCh)
	if congestedStatus.BitrateKbps >= 2500 || congestedStatus.BitrateKbps < 400 {
		t.Fatalf("congested session_status bitrate = %d, want step-down in [400, 2500)", congestedStatus.BitrateKbps)
	}

	// Applying stream_settings(high) updates controller, encoder quality/bitrate, and emits refreshed status.
	if _, err := tracker.applyStreamSettings(ctx, protocol.StreamSettings{Quality: "high"}); err != nil {
		t.Fatalf("applyStreamSettings(high) error = %v", err)
	}
	highStatus := recvStatusMessage(t, sess.ctrlCh)
	if highStatus.Quality != "high" || highStatus.Chroma != "4:4:4" || highStatus.BitrateKbps != 4000 {
		t.Fatalf("high session_status = %+v, want quality=high chroma=4:4:4 bitrate=4000", highStatus)
	}
	if got := enc.lastBitrate(); got != 4000 {
		t.Fatalf("encoder SetBitrate() = %d, want 4000", got)
	}
	if got := enc.lastQuality(); got != media.QualityHigh {
		t.Fatalf("encoder SetQuality() = %q, want high", got)
	}

	// Applying invalid quality is ignored safely without emitting or mutating state.
	if _, err := tracker.applyStreamSettings(ctx, protocol.StreamSettings{Quality: "bogus"}); err != nil {
		t.Fatalf("applyStreamSettings(bogus) error = %v", err)
	}
	select {
	case unexpected := <-sess.ctrlCh:
		t.Fatalf("unexpected status emission for bogus quality: %+v", unexpected)
	default:
	}

	close(frames)
	if err := <-done; err != nil {
		t.Fatalf("pumpCapturedFrames() error = %v", err)
	}
}

func TestDaemonSessionStatusAndStreamSettingsOverViewingSession(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome + ffmpeg session_status test in short mode")
	}
	realFFmpeg, err := media.DiscoverFFmpeg()
	if err != nil {
		t.Skipf("real ffmpeg unavailable: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	logFile := filepath.Join(t.TempDir(), "ffmpeg-status.log")
	fakeFFmpeg := filepath.Join(t.TempDir(), "fake-ffmpeg")
	script := fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
case " $* " in
  *" -c:v h264_nvenc "*|*" -c:v h264_vaapi "*|*" -c:v h264_videotoolbox "*)
    echo "hw unavailable" >&2
    exit 1
    ;;
esac
exec %q "$@"
`, logFile, realFFmpeg)
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile(fake-ffmpeg) error = %v", err)
	}

	pageSrv := startSolidColorPage(t, "#2060c0")
	sockPath := filepath.Join(t.TempDir(), "status-h264.sock")
	profileDir := filepath.Join(t.TempDir(), "profile-dir")
	daemon := startStatusTestDaemon(t, ctx, DaemonConfig{
		SocketPath:    sockPath,
		CDPProxyAddr:  "127.0.0.1:0",
		QUICAddr:      QUICAddrOff,
		UserDataDir:   profileDir,
		FFmpegBin:     fakeFFmpeg,
		HWAccel:       media.HWAccelAuto,
		InitialURL:    pageSrv.URL,
		InitialWidth:  640,
		InitialHeight: 360,
		Codec:         media.CodecH264,
	})

	conn, err := DialSocket(ctx, sockPath)
	if err != nil {
		t.Fatalf("DialSocket() error = %v", err)
	}
	hello, err := transport.ClientHandshake(ctx, conn, protocol.ClientHello{
		Version:  protocol.Version,
		Viewport: protocol.Viewport{Width: 640, Height: 360},
		Codecs:   []string{"h264"},
		Quality:  string(media.QualityHigh),
	})
	if err != nil {
		_ = conn.Close()
		t.Fatalf("ClientHandshake() error = %v", err)
	}
	if hello.Codec != string(media.CodecH264) {
		_ = conn.Close()
		t.Fatalf("ServerHello.Codec = %q, want h264", hello.Codec)
	}

	sess := transport.NewStreamSession(conn)
	defer sess.Close()

	// Critical ordering: workspace_state MUST arrive before session_status.
	firstMsg, err := sess.RecvControl(ctx)
	if err != nil {
		t.Fatalf("RecvControl(1st) error = %v", err)
	}
	if firstMsg.Type != protocol.MessageTypeWorkspaceState {
		t.Fatalf("first control message = %q, want %q", firstMsg.Type, protocol.MessageTypeWorkspaceState)
	}

	wantHigh := media.ViewportBaseBitrateKbpsForQuality(640, 360, media.QualityHigh)
	initStatus := waitForSessionStatus(t, ctx, sess, func(s protocol.SessionStatus) bool {
		return s.Codec == "h264"
	})
	if initStatus.Encoder != "libx264" || initStatus.Chroma != "4:4:4" {
		t.Fatalf("initial Encoder/Chroma = (%q, %q), want (libx264, 4:4:4)", initStatus.Encoder, initStatus.Chroma)
	}
	if initStatus.Quality != "high" || initStatus.BitrateKbps != wantHigh {
		t.Fatalf("initial status (quality=%q, bitrate=%d), want (high, %d)", initStatus.Quality, initStatus.BitrateKbps, wantHigh)
	}
	if initStatus.CDPProxyAddr == "" || initStatus.CDPProxyAddr != daemon.CDPProxyAddr() {
		t.Fatalf("initial CDPProxyAddr = %q, want %q", initStatus.CDPProxyAddr, daemon.CDPProxyAddr())
	}
	if initStatus.ProfileDir != profileDir {
		t.Fatalf("initial ProfileDir = %q, want %q", initStatus.ProfileDir, profileDir)
	}

	dec, err := media.NewFFmpegDecoder(media.DecoderConfig{Codec: media.CodecH264, FFmpegBin: realFFmpeg})
	if err != nil {
		t.Fatalf("NewFFmpegDecoder() error = %v", err)
	}
	defer dec.Close()
	waitForDecodedFrameSize(t, ctx, decodedStream{sess: sess, dec: dec}, frameSize{640, 360})

	// Hot update quality to low via stream_settings without dropping the Viewing Session.
	wantLow := media.ViewportBaseBitrateKbpsForQuality(640, 360, media.QualityLow)
	mustSendControl(t, ctx, sess, protocol.ControlMessage{
		Type:           protocol.MessageTypeStreamSettings,
		StreamSettings: &protocol.StreamSettings{Quality: string(media.QualityLow)},
	})
	lowStatus := waitForSessionStatus(t, ctx, sess, func(s protocol.SessionStatus) bool {
		return s.Quality == "low"
	})
	if lowStatus.BitrateKbps != wantLow {
		t.Fatalf("low status bitrate = %d, want %d", lowStatus.BitrateKbps, wantLow)
	}

	// Trigger a frame encode (PLI) so ffmpeg restarts at low bitrate, then wait until log has both bitrates.
	mustSendControl(t, ctx, sess, protocol.ControlMessage{Type: protocol.MessageTypeRequestKeyFrame})
	waitForDecodedFrameSize(t, ctx, decodedStream{sess: sess, dec: dec}, frameSize{640, 360})

	wantInitialFlag := fmt.Sprintf("-maxrate %dk", wantHigh)
	wantLowFlag := fmt.Sprintf("-maxrate %dk", wantLow)
	waitForLogContains(t, ctx, logFile, []string{wantInitialFlag, wantLowFlag})
}

func TestSessionStreamQualitySurvivesBrowserRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	logFile := filepath.Join(t.TempDir(), "ffmpeg-restart.log")
	fakeFFmpeg := filepath.Join(t.TempDir(), "fake-ffmpeg")
	script := fmt.Sprintf("#!/bin/sh\necho \"$@\" >> %q\nexec cat >/dev/null\n", logFile)
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile(fake-ffmpeg) error = %v", err)
	}

	d := &Daemon{
		cfg: DaemonConfig{
			Codec:       media.CodecH264,
			HWAccel:     media.HWAccelOff,
			FFmpegBin:   fakeFFmpeg,
			UserDataDir: "/tmp/restart-profile",
		},
	}
	sess := &statusTestSession{
		queueCap: 4,
		ctrlCh:   make(chan protocol.ControlMessage, 16),
	}
	vs := &ViewingSession{
		ClientHello: protocol.ClientHello{
			Viewport: protocol.Viewport{Width: 640, Height: 360},
			Quality:  string(media.QualityBalanced),
		},
		ServerHello: protocol.ServerHello{Codec: string(media.CodecH264)},
		Session:     sess,
	}
	state := newSessionState(vs.ClientHello)

	wantBalanced := media.ViewportBaseBitrateKbpsForQuality(640, 360, media.QualityBalanced)
	wantHigh := media.ViewportBaseBitrateKbpsForQuality(640, 360, media.QualityHigh)

	stream1, err := d.prepareSessionStream(ctx, vs, nil, state)
	if err != nil {
		t.Fatalf("prepareSessionStream(1) error = %v", err)
	}
	initStatus := recvStatusMessage(t, sess.ctrlCh)
	if initStatus.Quality != string(media.QualityBalanced) || initStatus.BitrateKbps != wantBalanced {
		_ = stream1.enc.Close()
		t.Fatalf("initial status = %+v, want quality=balanced bitrate=%d", initStatus, wantBalanced)
	}
	waitForLogContains(t, ctx, logFile, []string{fmt.Sprintf("-maxrate %dk", wantBalanced)})

	handler := controlHandler{status: stream1.status}
	if err := handler.handle(ctx, protocol.ControlMessage{
		Type:           protocol.MessageTypeStreamSettings,
		StreamSettings: &protocol.StreamSettings{Quality: string(media.QualityHigh)},
	}); err != nil {
		_ = stream1.enc.Close()
		t.Fatalf("handle(stream_settings=high) error = %v", err)
	}
	updatedStatus := recvStatusMessage(t, sess.ctrlCh)
	if updatedStatus.Quality != string(media.QualityHigh) || updatedStatus.BitrateKbps != wantHigh {
		_ = stream1.enc.Close()
		t.Fatalf("updated status = %+v, want quality=high bitrate=%d", updatedStatus, wantHigh)
	}
	_ = stream1.enc.Close()

	// Simulate mid-session browser restart: vs.ClientHello.Quality is still "balanced",
	// but the recovered stream must preserve the hot-updated "high" quality preset.
	stream2, err := d.prepareSessionStream(ctx, vs, nil, state)
	if err != nil {
		t.Fatalf("prepareSessionStream(2) error = %v", err)
	}
	defer func() { _ = stream2.enc.Close() }()

	recoveredStatus := recvStatusMessage(t, sess.ctrlCh)
	if recoveredStatus.Quality != string(media.QualityHigh) || recoveredStatus.BitrateKbps != wantHigh {
		t.Fatalf("recovered status = %+v, want quality=high bitrate=%d", recoveredStatus, wantHigh)
	}
	if stream2.bitrateCtrl == nil || stream2.bitrateCtrl.Quality() != media.QualityHigh {
		t.Fatalf("recovered bitrateCtrl quality = %v, want high", stream2.bitrateCtrl)
	}
	waitForLogContains(t, ctx, logFile, []string{
		fmt.Sprintf("-maxrate %dk", wantBalanced),
		fmt.Sprintf("-maxrate %dk", wantHigh),
	})
}

func waitForLogContains(t *testing.T, ctx context.Context, path string, wants []string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var last string
	for {
		if data, err := os.ReadFile(path); err == nil {
			last = string(data)
			all := true
			for _, w := range wants {
				if !strings.Contains(last, w) {
					all = false
					break
				}
			}
			if all {
				return
			}
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			t.Fatalf("log %s missing %v:\n%s", path, wants, last)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestDaemonRawSessionStatusReportsUncompressedAndHandlesStreamSettings(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome raw session_status test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	pageSrv := startSolidColorPage(t, "#cc3344")
	sockPath := filepath.Join(t.TempDir(), "status-raw.sock")
	profileDir := filepath.Join(t.TempDir(), "raw-profile")
	daemon := startStatusTestDaemon(t, ctx, DaemonConfig{
		SocketPath:    sockPath,
		CDPProxyAddr:  "127.0.0.1:0",
		QUICAddr:      QUICAddrOff,
		UserDataDir:   profileDir,
		FFmpegBin:     "/nonexistent-ffmpeg-must-not-run",
		InitialURL:    pageSrv.URL,
		InitialWidth:  320,
		InitialHeight: 240,
	})

	conn, err := DialSocket(ctx, sockPath)
	if err != nil {
		t.Fatalf("DialSocket() error = %v", err)
	}
	if _, err := transport.ClientHandshake(ctx, conn, protocol.ClientHello{
		Version:  protocol.Version,
		Viewport: protocol.Viewport{Width: 320, Height: 240},
		Codecs:   []string{"raw"},
	}); err != nil {
		_ = conn.Close()
		t.Fatalf("ClientHandshake() error = %v", err)
	}
	sess := transport.NewStreamSession(conn)
	defer sess.Close()

	firstMsg, err := sess.RecvControl(ctx)
	if err != nil || firstMsg.Type != protocol.MessageTypeWorkspaceState {
		t.Fatalf("first control message = (%+v, %v), want workspace_state", firstMsg, err)
	}

	initStatus := waitForSessionStatus(t, ctx, sess, func(s protocol.SessionStatus) bool {
		return s.Codec == "raw"
	})
	if initStatus.Encoder != "raw" || initStatus.Chroma != "" || initStatus.BitrateKbps != 0 || initStatus.Quality != "balanced" ||
		initStatus.CDPProxyAddr != daemon.CDPProxyAddr() || initStatus.ProfileDir != profileDir {
		t.Fatalf("raw initial session_status = %+v", initStatus)
	}

	mustSendControl(t, ctx, sess, protocol.ControlMessage{
		Type:           protocol.MessageTypeStreamSettings,
		StreamSettings: &protocol.StreamSettings{Quality: "high"},
	})
	updated := waitForSessionStatus(t, ctx, sess, func(s protocol.SessionStatus) bool {
		return s.Quality == "high"
	})
	if updated.BitrateKbps != 0 || updated.Encoder != "raw" {
		t.Fatalf("raw updated session_status = %+v, want encoder=raw bitrate=0", updated)
	}
}

func startStatusTestDaemon(t *testing.T, ctx context.Context, cfg DaemonConfig) *Daemon {
	t.Helper()
	daemon, err := NewDaemon(cfg)
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- daemon.Run(runCtx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	waitReady(t, daemon.Ready(), done)
	return daemon
}

func waitForSessionStatus(
	t *testing.T,
	ctx context.Context,
	sess transport.Session,
	match func(protocol.SessionStatus) bool,
) protocol.SessionStatus {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		msg, err := sess.RecvControl(waitCtx)
		if err != nil {
			t.Fatalf("RecvControl(session_status) error = %v", err)
		}
		if msg.Type == protocol.MessageTypeSessionStatus && msg.SessionStatus != nil && match(*msg.SessionStatus) {
			return *msg.SessionStatus
		}
	}
}

func recvStatusMessage(t *testing.T, ch <-chan protocol.ControlMessage) protocol.SessionStatus {
	t.Helper()
	select {
	case msg := <-ch:
		if msg.Type != protocol.MessageTypeSessionStatus || msg.SessionStatus == nil {
			t.Fatalf("got control message %+v, want session_status", msg)
		}
		return *msg.SessionStatus
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for session_status control message")
		return protocol.SessionStatus{}
	}
}

type statusTestEncoder struct {
	mu           sync.Mutex
	activeEnc    string
	nextFallback string
	bitrateKbps  int
	quality      media.QualityPreset
}

func (e *statusTestEncoder) ActiveEncoder() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.activeEnc
}

func (e *statusTestEncoder) ActiveChroma() media.ChromaSubsampling {
	e.mu.Lock()
	defer e.mu.Unlock()
	return media.ChromaForEncoder(e.activeEnc)
}

func (e *statusTestEncoder) SetQuality(preset media.QualityPreset) {
	e.mu.Lock()
	e.quality = preset
	if preset == media.QualityHigh {
		e.activeEnc = "libx264"
	}
	e.mu.Unlock()
}

func (e *statusTestEncoder) lastQuality() media.QualityPreset {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.quality
}

func (e *statusTestEncoder) fallbackOnNextEncode(encName string) {
	e.mu.Lock()
	e.nextFallback = encName
	e.mu.Unlock()
}

func (e *statusTestEncoder) SetBitrate(kbps int) {
	e.mu.Lock()
	e.bitrateKbps = kbps
	e.mu.Unlock()
}

func (e *statusTestEncoder) lastBitrate() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.bitrateKbps
}

func (e *statusTestEncoder) Encode(frame *media.Frame) (*media.EncodedPacket, error) {
	e.mu.Lock()
	if e.nextFallback != "" {
		e.activeEnc = e.nextFallback
		e.nextFallback = ""
	}
	e.mu.Unlock()
	return &media.EncodedPacket{
		Codec:     media.CodecH264,
		Data:      []byte{1, 2, 3, 4},
		Timestamp: frame.Timestamp,
		KeyFrame:  true,
	}, nil
}

func (e *statusTestEncoder) Close() error { return nil }

type statusTestSession struct {
	mu       sync.Mutex
	queueCap int
	queued   int
	dropped  uint64
	ctrlCh   chan protocol.ControlMessage
}

func (s *statusTestSession) setCongested(queued int, bumpDrop bool) {
	s.mu.Lock()
	s.queued = queued
	if bumpDrop {
		s.dropped++
	}
	s.mu.Unlock()
}

func (s *statusTestSession) VideoSendStats() transport.VideoSendStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return transport.VideoSendStats{
		QueuedFrames:  s.queued,
		QueueCapacity: s.queueCap,
		DroppedFrames: s.dropped,
	}
}

func (s *statusTestSession) SendVideo(context.Context, transport.VideoPacket) error { return nil }

func (s *statusTestSession) RecvVideo(ctx context.Context) (transport.VideoPacket, error) {
	<-ctx.Done()
	return transport.VideoPacket{}, ctx.Err()
}

func (s *statusTestSession) SendControl(_ context.Context, msg protocol.ControlMessage) error {
	s.ctrlCh <- msg
	return nil
}

func (s *statusTestSession) RecvControl(ctx context.Context) (protocol.ControlMessage, error) {
	<-ctx.Done()
	return protocol.ControlMessage{}, ctx.Err()
}

func (s *statusTestSession) Close() error { return nil }

func TestSessionStatusThrottlesPeriodicPipelineMetricsAndEmitsCoreChangesImmediately(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	var clockMu sync.Mutex
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	readClock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	enc := &statusTestEncoder{activeEnc: "libx264", bitrateKbps: 2500}
	sess := &statusTestSession{queueCap: 16, ctrlCh: make(chan protocol.ControlMessage, 32)}
	ctrl := media.NewBitrateController(media.BitrateConfig{Quality: media.QualityBalanced, Now: readClock}, 640, 360)
	metrics := newPipelineMetrics()

	tracker := newSessionStatusTracker(sessionStatusSpec{
		sess:            sess,
		codec:           media.CodecH264,
		enc:             enc,
		bitrateCtrl:     ctrl,
		quality:         media.QualityBalanced,
		metrics:         metrics,
		metricsInterval: 500 * time.Millisecond,
		now:             readClock,
	})

	if err := tracker.emitInitial(ctx); err != nil {
		t.Fatalf("emitInitial() error = %v", err)
	}
	if first := recvStatusMessage(t, sess.ctrlCh); first.Pipeline != nil {
		t.Fatalf("initial Pipeline = %+v, want nil before first frame", first.Pipeline)
	}

	metrics.record(frameMetricSample{
		codec:         "h264",
		captureWait:   4 * time.Millisecond,
		hasCapture:    true,
		encodeDur:     2 * time.Millisecond,
		hasEncode:     true,
		sendDur:       1 * time.Millisecond,
		queueDepth:    1,
		queueCapacity: 16,
	})
	advanceClock(100 * time.Millisecond)
	if err := tracker.emitIfChanged(ctx); err != nil {
		t.Fatalf("emitIfChanged(early) error = %v", err)
	}
	select {
	case unexpected := <-sess.ctrlCh:
		t.Fatalf("metrics-only status emitted before interval: %+v", unexpected)
	default:
	}

	advanceClock(400 * time.Millisecond)
	if err := tracker.emitIfChanged(ctx); err != nil {
		t.Fatalf("emitIfChanged(due) error = %v", err)
	}
	due := recvStatusMessage(t, sess.ctrlCh)
	if due.Pipeline == nil || due.Pipeline.FramesSent != 1 || due.Pipeline.CaptureWaitMs != 4 ||
		due.Pipeline.EncodeMs != 2 || due.Pipeline.SendMs != 1 || due.Pipeline.CodecFrames["h264"] != 1 {
		t.Fatalf("due Pipeline = %+v", due.Pipeline)
	}

	// Idle period with no new frames emits nothing even past the interval.
	advanceClock(time.Second)
	if err := tracker.emitIfChanged(ctx); err != nil {
		t.Fatalf("emitIfChanged(idle) error = %v", err)
	}
	select {
	case unexpected := <-sess.ctrlCh:
		t.Fatalf("unexpected idle status emission: %+v", unexpected)
	default:
	}

	// New PNG frame after >= interval emits immediately with updated breakdown.
	metrics.record(frameMetricSample{
		codec:         "png",
		captureWait:   6 * time.Millisecond,
		hasCapture:    true,
		sendDur:       1 * time.Millisecond,
		queueCapacity: 16,
	})
	if err := tracker.emitIfChanged(ctx); err != nil {
		t.Fatalf("emitIfChanged(png) error = %v", err)
	}
	pngMsg := recvStatusMessage(t, sess.ctrlCh)
	if pngMsg.Pipeline == nil || pngMsg.Pipeline.FramesSent != 2 || pngMsg.Pipeline.ActiveMode != "png" ||
		pngMsg.Pipeline.CodecFrames["h264"] != 1 || pngMsg.Pipeline.CodecFrames["png"] != 1 {
		t.Fatalf("png Pipeline = %+v", pngMsg.Pipeline)
	}

	// Core change (stream_settings) emits immediately without waiting for metricsInterval.
	advanceClock(50 * time.Millisecond)
	if _, err := tracker.applyStreamSettings(ctx, protocol.StreamSettings{Quality: "high"}); err != nil {
		t.Fatalf("applyStreamSettings(high) error = %v", err)
	}
	coreMsg := recvStatusMessage(t, sess.ctrlCh)
	if coreMsg.Quality != "high" || coreMsg.Pipeline == nil || coreMsg.Pipeline.FramesSent != 2 {
		t.Fatalf("core change status = %+v, want quality=high with pipeline", coreMsg)
	}
}

func TestVideoPumpRecordsPipelineMetricsAndEmitsOnStatusTicker(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	enc := &statusTestEncoder{activeEnc: "libx264", bitrateKbps: 2500}
	sess := &statusTestSession{queueCap: 16, queued: 1, dropped: 2, ctrlCh: make(chan protocol.ControlMessage, 16)}
	metrics := newPipelineMetrics()
	tracker := newSessionStatusTracker(sessionStatusSpec{
		sess:            sess,
		codec:           media.CodecH264,
		enc:             enc,
		quality:         media.QualityBalanced,
		metrics:         metrics,
		metricsInterval: 30 * time.Millisecond,
	})
	if err := tracker.emitInitial(ctx); err != nil {
		t.Fatalf("emitInitial() error = %v", err)
	}
	_ = recvStatusMessage(t, sess.ctrlCh)

	frames := make(chan chrome.CapturedFrame, 4)
	done := make(chan error, 1)
	go func() {
		done <- pumpCapturedFrames(ctx, framePump{
			sess:           sess,
			frames:         frames,
			enc:            enc,
			metrics:        metrics,
			statusInterval: 20 * time.Millisecond,
			onStatusCheck:  tracker.emitIfChanged,
		})
	}()

	frames <- chrome.CapturedFrame{
		Width:      16,
		Height:     16,
		Data:       make([]byte, 16*16*4),
		CapturedAt: time.Now().Add(-3 * time.Millisecond),
	}
	frames <- chrome.CapturedFrame{
		Width:      16,
		Height:     16,
		PNG:        []byte{0x89, 'P', 'N', 'G'},
		CapturedAt: time.Now().Add(-2 * time.Millisecond),
	}

	var got protocol.SessionStatus
	deadline := time.After(2 * time.Second)
	for got.Pipeline == nil || got.Pipeline.FramesSent < 2 {
		select {
		case msg := <-sess.ctrlCh:
			if msg.SessionStatus != nil {
				got = *msg.SessionStatus
			}
		case <-deadline:
			t.Fatalf("timed out waiting for pipeline status with 2 frames; last = %+v", got)
		}
	}
	p := got.Pipeline
	if p.CaptureWaitMs <= 0 || p.EncodeMs <= 0 || p.SendMs <= 0 {
		t.Fatalf("expected positive stage timings, got %+v", p)
	}
	if p.QueueDepth != 1 || p.QueueCapacity != 16 || p.DroppedFrames != 2 {
		t.Fatalf("queue stats = %+v, want depth=1 cap=16 drop=2", p)
	}
	if p.CodecFrames["h264"] != 1 || p.CodecFrames["png"] != 1 || p.ActiveMode != "png" {
		t.Fatalf("codec breakdown = mode=%q map=%v", p.ActiveMode, p.CodecFrames)
	}

	close(frames)
	if err := <-done; err != nil {
		t.Fatalf("pumpCapturedFrames() error = %v", err)
	}
}

func TestDaemonLiveQualitySwitchTogglesFullChromaAndHWWithoutReconnect(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome + ffmpeg live quality policy test in short mode")
	}
	realFFmpeg, err := media.DiscoverFFmpeg()
	if err != nil {
		t.Skipf("real ffmpeg unavailable: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()

	logFile := filepath.Join(t.TempDir(), "ffmpeg-live-policy.log")
	fakeFFmpeg := filepath.Join(t.TempDir(), "fake-hw-ffmpeg")
	script := fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
case " $* " in
  *" -c:v h264_nvenc "*|*" -c:v h264_videotoolbox "*)
    size="640x360"
    prev=""
    for arg in "$@"; do
      if [ "$prev" = "-s" ]; then
        size="$arg"
      fi
      prev="$arg"
    done
    case " $* " in
      *" -frames:v 1 "*)
        exec %q -hide_banner -loglevel error -f rawvideo -pix_fmt rgba -s "$size" -r 30 -i pipe:0 -frames:v 1 -c:v libx264 -preset ultrafast -tune zerolatency -pix_fmt yuv420p -f flv pipe:1
        ;;
      *)
        exec %q -hide_banner -loglevel error -f rawvideo -pix_fmt rgba -s "$size" -r 30 -i pipe:0 -c:v libx264 -preset ultrafast -tune zerolatency -pix_fmt yuv420p -f flv pipe:1
        ;;
    esac
    ;;
esac
exec %q "$@"
`, logFile, realFFmpeg, realFFmpeg, realFFmpeg)
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile(fake-hw-ffmpeg) error = %v", err)
	}

	pageSrv := startSolidColorPage(t, "#2060c0")
	sockPath := filepath.Join(t.TempDir(), "live-policy.sock")
	startStatusTestDaemon(t, ctx, DaemonConfig{
		SocketPath:    sockPath,
		CDPProxyAddr:  "127.0.0.1:0",
		QUICAddr:      QUICAddrOff,
		UserDataDir:   filepath.Join(t.TempDir(), "profile"),
		FFmpegBin:     fakeFFmpeg,
		HWAccel:       media.HWAccelAuto,
		InitialURL:    pageSrv.URL,
		InitialWidth:  640,
		InitialHeight: 360,
		Codec:         media.CodecH264,
	})

	conn, err := DialSocket(ctx, sockPath)
	if err != nil {
		t.Fatalf("DialSocket() error = %v", err)
	}
	if _, err := transport.ClientHandshake(ctx, conn, protocol.ClientHello{
		Version:  protocol.Version,
		Viewport: protocol.Viewport{Width: 640, Height: 360},
		Codecs:   []string{"h264"},
		Quality:  string(media.QualityHigh),
	}); err != nil {
		_ = conn.Close()
		t.Fatalf("ClientHandshake() error = %v", err)
	}
	sess := transport.NewStreamSession(conn)
	defer sess.Close()

	initStatus := waitForSessionStatus(t, ctx, sess, func(s protocol.SessionStatus) bool {
		return s.Codec == "h264"
	})
	if initStatus.Encoder != "libx264" || initStatus.Chroma != "4:4:4" || initStatus.Quality != "high" {
		t.Fatalf("initial high status = %+v, want encoder=libx264 chroma=4:4:4 quality=high", initStatus)
	}

	dec, err := media.NewFFmpegDecoder(media.DecoderConfig{Codec: media.CodecH264, FFmpegBin: realFFmpeg})
	if err != nil {
		t.Fatalf("NewFFmpegDecoder() error = %v", err)
	}
	defer dec.Close()
	waitForDecodedFrameSize(t, ctx, decodedStream{sess: sess, dec: dec}, frameSize{640, 360})

	initialLog, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("ReadFile(%s) error = %v", logFile, err)
	}
	if !strings.Contains(string(initialLog), "-c:v libx264") || !strings.Contains(string(initialLog), "-pix_fmt yuv444p") {
		t.Fatalf("initial high log missing libx264 yuv444p:\n%s", initialLog)
	}
	if strings.Contains(string(initialLog), "-c:v h264_") {
		t.Fatalf("initial high log unexpectedly probed/used HW encoder:\n%s", initialLog)
	}

	// Switch live from high -> balanced: selects verified 4:2:0 HW encoder immediately without reconnect.
	mustSendControl(t, ctx, sess, protocol.ControlMessage{
		Type:           protocol.MessageTypeStreamSettings,
		StreamSettings: &protocol.StreamSettings{Quality: string(media.QualityBalanced)},
	})
	balStatus := waitForSessionStatus(t, ctx, sess, func(s protocol.SessionStatus) bool {
		return s.Quality == "balanced"
	})
	if balStatus.Encoder == "libx264" || balStatus.Chroma != "4:2:0" {
		t.Fatalf("balanced status = %+v, want HW encoder with chroma=4:2:0", balStatus)
	}
	waitForDecodedFrameSize(t, ctx, decodedStream{sess: sess, dec: dec}, frameSize{640, 360})
	waitForLogContains(t, ctx, logFile, []string{"-c:v " + balStatus.Encoder})

	// Switch live back balanced -> high: returns to libx264 4:4:4 without reconnect.
	time.Sleep(180 * time.Millisecond)
	mustSendControl(t, ctx, sess, protocol.ControlMessage{
		Type:           protocol.MessageTypeStreamSettings,
		StreamSettings: &protocol.StreamSettings{Quality: string(media.QualityHigh)},
	})
	highStatus := waitForSessionStatus(t, ctx, sess, func(s protocol.SessionStatus) bool {
		return s.Quality == "high" && s.Chroma == "4:4:4"
	})
	if highStatus.Encoder != "libx264" {
		t.Fatalf("high2 status = %+v, want encoder=libx264 chroma=4:4:4", highStatus)
	}
	waitForDecodedFrameSize(t, ctx, decodedStream{sess: sess, dec: dec}, frameSize{640, 360})
}
