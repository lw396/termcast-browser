package serve

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/transport"
)

type stubVideoSession struct {
	mu      sync.Mutex
	sent    []transport.VideoPacket
	sentCh  chan struct{}
	dropped atomic.Uint64
}

func (s *stubVideoSession) SendVideo(_ context.Context, pkt transport.VideoPacket) error {
	s.mu.Lock()
	s.sent = append(s.sent, pkt)
	s.mu.Unlock()
	select {
	case s.sentCh <- struct{}{}:
	default:
	}
	return nil
}

func (s *stubVideoSession) RecvVideo(ctx context.Context) (transport.VideoPacket, error) {
	<-ctx.Done()
	return transport.VideoPacket{}, ctx.Err()
}

func (s *stubVideoSession) SendControl(context.Context, protocol.ControlMessage) error { return nil }

func (s *stubVideoSession) RecvControl(ctx context.Context) (protocol.ControlMessage, error) {
	<-ctx.Done()
	return protocol.ControlMessage{}, ctx.Err()
}

func (s *stubVideoSession) Close() error { return nil }

func (s *stubVideoSession) VideoSendStats() transport.VideoSendStats {
	return transport.VideoSendStats{QueueCapacity: 4, DroppedFrames: s.dropped.Load()}
}

func (s *stubVideoSession) sentCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sent)
}

func TestPumpCapturedFramesSkipsKeyFrameReencodeForRawEncoder(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	sess := &stubVideoSession{sentCh: make(chan struct{}, 4)}
	frames := make(chan chrome.CapturedFrame)
	keyReqs := make(chan struct{})

	done := make(chan error, 1)
	go func() {
		done <- pumpCapturedFrames(ctx, framePump{
			sess:             sess,
			frames:           frames,
			enc:              media.NewRawEncoder(),
			keyFrameRequests: keyReqs,
		})
	}()

	frames <- chrome.CapturedFrame{Width: 2, Height: 2, Data: make([]byte, 16), Timestamp: time.Millisecond}
	<-sess.sentCh

	sess.dropped.Add(1)
	keyReqs <- struct{}{}
	close(frames)

	if err := <-done; err != nil {
		t.Fatalf("pumpCapturedFrames() error = %v", err)
	}
	if got := sess.sentCount(); got != 1 {
		t.Fatalf("raw encoder sent %d frames, want 1 (no redundant keyframe re-encode)", got)
	}
}

type countingLossyEncoder struct {
	encodeCalls  atomic.Int32
	keyFrameReqs atomic.Int32
	forceKey     atomic.Bool
}

func (e *countingLossyEncoder) Encode(frame *media.Frame) (*media.EncodedPacket, error) {
	e.encodeCalls.Add(1)
	return &media.EncodedPacket{
		Codec:     media.CodecH264,
		Data:      []byte("h264-frame"),
		Timestamp: frame.Timestamp,
		KeyFrame:  e.forceKey.Swap(false),
	}, nil
}

func (e *countingLossyEncoder) RequestKeyFrame() {
	e.keyFrameReqs.Add(1)
	e.forceKey.Store(true)
}

func (e *countingLossyEncoder) Close() error { return nil }

func TestPumpCapturedFramesForwardsPNGDirectlyBypassingLossyEncoder(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	sess := &stubVideoSession{sentCh: make(chan struct{}, 8)}
	enc := &countingLossyEncoder{}
	frames := make(chan chrome.CapturedFrame)
	keyReqs := make(chan struct{})

	done := make(chan error, 1)
	go func() {
		done <- pumpCapturedFrames(ctx, framePump{
			sess:             sess,
			frames:           frames,
			enc:              enc,
			keyFrameRequests: keyReqs,
		})
	}()

	// 1. Motion frame encodes through the lossy video encoder.
	frames <- chrome.CapturedFrame{Width: 4, Height: 4, Data: make([]byte, 64), Timestamp: 10 * time.Millisecond}
	<-sess.sentCh
	if got := enc.encodeCalls.Load(); got != 1 {
		t.Fatalf("encodeCalls after motion frame = %d, want 1", got)
	}

	// 2. Idle lossless PNG frame bypasses the lossy video encoder completely.
	pngPayload := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 1, 2, 3}
	frames <- chrome.CapturedFrame{Width: 4, Height: 4, PNG: pngPayload, Timestamp: 20 * time.Millisecond}
	<-sess.sentCh
	if got := enc.encodeCalls.Load(); got != 1 {
		t.Fatalf("PNG frame called lossy encoder (encodeCalls=%d), want 1", got)
	}

	// 3. Keyframe request while idle on PNG still arms encoder for next motion frame and resends PNG directly.
	keyReqs <- struct{}{}
	<-sess.sentCh
	if got := enc.encodeCalls.Load(); got != 1 {
		t.Fatalf("keyframe request on PNG called lossy encoder (encodeCalls=%d), want 1", got)
	}
	if got := enc.keyFrameReqs.Load(); got != 1 {
		t.Fatalf("keyFrameReqs = %d, want 1 so next motion frame starts with keyframe", got)
	}

	// 4. Next motion frame goes through lossy encoder and emits a keyframe.
	frames <- chrome.CapturedFrame{Width: 4, Height: 4, Data: make([]byte, 64), Timestamp: 30 * time.Millisecond}
	<-sess.sentCh
	close(frames)

	if err := <-done; err != nil {
		t.Fatalf("pumpCapturedFrames() error = %v", err)
	}
	if got := enc.encodeCalls.Load(); got != 2 {
		t.Fatalf("final encodeCalls = %d, want 2", got)
	}

	sess.mu.Lock()
	sent := append([]transport.VideoPacket(nil), sess.sent...)
	sess.mu.Unlock()
	if len(sent) != 4 {
		t.Fatalf("sent %d packets, want 4", len(sent))
	}
	if sent[0].Codec != string(media.CodecH264) {
		t.Fatalf("pkt[0].Codec = %q, want h264", sent[0].Codec)
	}
	if sent[1].Codec != string(media.CodecPNG) || !sent[1].KeyFrame || !bytes.Equal(sent[1].Data, pngPayload) {
		t.Fatalf("pkt[1] = {Codec:%q KeyFrame:%v len:%d}, want png payload", sent[1].Codec, sent[1].KeyFrame, len(sent[1].Data))
	}
	if sent[2].Codec != string(media.CodecPNG) || !bytes.Equal(sent[2].Data, pngPayload) {
		t.Fatalf("pkt[2] after keyframe req = {Codec:%q len:%d}, want resent png payload", sent[2].Codec, len(sent[2].Data))
	}
	if sent[3].Codec != string(media.CodecH264) || !sent[3].KeyFrame {
		t.Fatalf("pkt[3] resumed motion = {Codec:%q KeyFrame:%v}, want h264 keyframe", sent[3].Codec, sent[3].KeyFrame)
	}
}

type restartSimEncoder struct {
	mu           sync.Mutex
	width        int
	height       int
	bitrateKbps  int
	forceKey     bool
	restartDelay time.Duration
	restarts     atomic.Uint64
	encodeCalls  atomic.Int32
	keyFrameReqs atomic.Int32
	bitrateSets  []int
}

func (e *restartSimEncoder) Encode(frame *media.Frame) (*media.EncodedPacket, error) {
	e.encodeCalls.Add(1)
	e.mu.Lock()
	restarted := e.width == 0 || e.width != frame.Width || e.height != frame.Height || e.forceKey
	if restarted {
		e.width = frame.Width
		e.height = frame.Height
		e.forceKey = false
		e.restarts.Add(1)
	}
	delay := e.restartDelay
	e.mu.Unlock()

	if restarted && delay > 0 {
		time.Sleep(delay)
	}
	return &media.EncodedPacket{
		Codec:     media.CodecH264,
		Data:      []byte("h264"),
		Timestamp: frame.Timestamp,
		KeyFrame:  restarted,
	}, nil
}

func (e *restartSimEncoder) Close() error { return nil }

func (e *restartSimEncoder) RequestKeyFrame() {
	e.keyFrameReqs.Add(1)
	e.mu.Lock()
	e.forceKey = true
	e.mu.Unlock()
}

func (e *restartSimEncoder) SetBitrate(kbps int) {
	e.mu.Lock()
	e.bitrateKbps = kbps
	e.bitrateSets = append(e.bitrateSets, kbps)
	e.mu.Unlock()
}

func (e *restartSimEncoder) RestartCount() uint64 {
	return e.restarts.Load()
}

type delayedVideoSession struct {
	stubVideoSession
	sendDelay atomic.Int64
}

func (s *delayedVideoSession) SendVideo(ctx context.Context, pkt transport.VideoPacket) error {
	if d := time.Duration(s.sendDelay.Load()); d > 0 {
		time.Sleep(d)
	}
	return s.stubVideoSession.SendVideo(ctx, pkt)
}

func TestPumpCapturedFramesSlowEncoderRestartDoesNotStepDownBitrate(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	sess := &delayedVideoSession{stubVideoSession: stubVideoSession{sentCh: make(chan struct{}, 16)}}
	enc := &restartSimEncoder{bitrateKbps: 2500, restartDelay: 80 * time.Millisecond}
	ctrl := media.NewBitrateController(media.BitrateConfig{
		CongestionSamples:  2,
		SlowSendThreshold:  40 * time.Millisecond,
		StepDownCooldown:   50 * time.Millisecond,
		RestartGracePeriod: 150 * time.Millisecond,
	}, 1280, 720)
	frames := make(chan chrome.CapturedFrame, 8)
	keyReqs := make(chan struct{}, 4)

	done := make(chan error, 1)
	go func() {
		done <- pumpCapturedFrames(ctx, framePump{
			sess:             sess,
			frames:           frames,
			enc:              enc,
			keyFrameRequests: keyReqs,
			bitrateCtrl:      ctrl,
		})
	}()

	// Slow encoder restart + post-restart IDR burst spike inside grace window must NOT step down bitrate.
	sess.sendDelay.Store(int64(60 * time.Millisecond))
	frames <- chrome.CapturedFrame{Width: 1280, Height: 720, Data: make([]byte, 16), Timestamp: 10 * time.Millisecond}
	<-sess.sentCh
	frames <- chrome.CapturedFrame{Width: 1280, Height: 720, Data: make([]byte, 16), Timestamp: 20 * time.Millisecond}
	<-sess.sentCh
	keyReqs <- struct{}{}
	<-sess.sentCh
	frames <- chrome.CapturedFrame{Width: 1280, Height: 720, Data: make([]byte, 16), Timestamp: 30 * time.Millisecond}
	<-sess.sentCh
	if got := ctrl.TargetKbps(); got != 2500 {
		t.Fatalf("TargetKbps() after slow restarts = %d, want 2500 (no false congestion step-down)", got)
	}

	// After the restart grace period expires, genuine slow transport sends DO step down bitrate.
	time.Sleep(180 * time.Millisecond)
	for i := range 2 {
		frames <- chrome.CapturedFrame{Width: 1280, Height: 720, Data: make([]byte, 16), Timestamp: time.Duration(50+i*10) * time.Millisecond}
		<-sess.sentCh
	}
	close(frames)
	if err := <-done; err != nil {
		t.Fatalf("pumpCapturedFrames() error = %v", err)
	}
	if got := ctrl.TargetKbps(); got >= 2500 {
		t.Fatalf("TargetKbps() after genuine slow transport = %d, want < 2500", got)
	}
}

func TestPumpCapturedFramesSuppressesInFlightPLIBurstAndRecoversOnRetry(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	sess := &stubVideoSession{sentCh: make(chan struct{}, 16)}
	enc := &restartSimEncoder{restartDelay: 20 * time.Millisecond}
	frames := make(chan chrome.CapturedFrame, 8)
	pliCh := make(chan struct{}, 1)

	done := make(chan error, 1)
	go func() {
		done <- pumpCapturedFrames(ctx, framePump{
			sess:        sess,
			frames:      frames,
			enc:         enc,
			pliRequests: pliCh,
		})
	}()

	// Initial frame emits a keyframe.
	frames <- chrome.CapturedFrame{Width: 4, Height: 4, Data: make([]byte, 64), Timestamp: 10 * time.Millisecond}
	<-sess.sentCh

	// Burst of in-flight PLIs within 90ms right after the fresh keyframe must be suppressed (0 extra restarts).
	for range 5 {
		select {
		case pliCh <- struct{}{}:
		default:
		}
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(180 * time.Millisecond)
	if got := enc.RestartCount(); got != 1 {
		t.Fatalf("RestartCount() after in-flight PLI burst = %d, want 1 (no redundant second restart)", got)
	}

	// A genuine viewer retry PLI arriving after the suppression window triggers ONE immediate recovery,
	// and immediate follow-up burst PLIs are suppressed.
	for range 5 {
		select {
		case pliCh <- struct{}{}:
		default:
		}
		time.Sleep(15 * time.Millisecond)
	}
	select {
	case <-sess.sentCh:
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("timed out waiting for post-window PLI recovery keyframe")
	}

	time.Sleep(220 * time.Millisecond)
	close(frames)
	if err := <-done; err != nil {
		t.Fatalf("pumpCapturedFrames() error = %v", err)
	}
	if got := enc.RestartCount(); got != 2 {
		t.Fatalf("RestartCount() after retry PLI burst = %d, want 2 (1 initial + 1 single recovery)", got)
	}
}

func TestPumpCapturedFramesDropTriggersSingleRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	sess := &stubVideoSession{sentCh: make(chan struct{}, 16)}
	enc := &restartSimEncoder{}
	frames := make(chan chrome.CapturedFrame, 8)

	done := make(chan error, 1)
	go func() {
		done <- pumpCapturedFrames(ctx, framePump{
			sess:   sess,
			frames: frames,
			enc:    enc,
		})
	}()

	// Frame 1: initial keyframe.
	frames <- chrome.CapturedFrame{Width: 4, Height: 4, Data: make([]byte, 64), Timestamp: 10 * time.Millisecond}
	<-sess.sentCh

	// Frame 2: P-frame experiences a packet drop.
	sess.dropped.Add(1)
	frames <- chrome.CapturedFrame{Width: 4, Height: 4, Data: make([]byte, 64), Timestamp: 40 * time.Millisecond}
	<-sess.sentCh

	// Automatic recovery timer emits one recovery keyframe.
	select {
	case <-sess.sentCh:
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("timed out waiting for drop recovery keyframe")
	}

	time.Sleep(250 * time.Millisecond)
	close(frames)
	if err := <-done; err != nil {
		t.Fatalf("pumpCapturedFrames() error = %v", err)
	}
	if got := enc.RestartCount(); got != 2 {
		t.Fatalf("RestartCount() after drop recovery = %d, want 2", got)
	}
	sess.mu.Lock()
	last := sess.sent[len(sess.sent)-1]
	sess.mu.Unlock()
	if !last.KeyFrame {
		t.Fatal("expected recovery packet after drop to be a keyframe")
	}
}

func TestPumpCapturedFramesRecoveryUsesFreshestQueuedFrame(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	sess := &delayedVideoSession{stubVideoSession: stubVideoSession{sentCh: make(chan struct{}, 16)}}
	enc := &restartSimEncoder{}
	frames := make(chan chrome.CapturedFrame, 8)
	pliCh := make(chan struct{}, 1)

	done := make(chan error, 1)
	go func() {
		done <- pumpCapturedFrames(ctx, framePump{
			sess:        sess,
			frames:      frames,
			enc:         enc,
			pliRequests: pliCh,
		})
	}()

	// Initial 4x4 keyframe, then wait past minPLIInterval so a subsequent PLI can execute immediately.
	frames <- chrome.CapturedFrame{Width: 4, Height: 4, Data: make([]byte, 64), Timestamp: 10 * time.Millisecond}
	<-sess.sentCh
	time.Sleep(270 * time.Millisecond)

	// Send a P-frame that briefly pauses in SendVideo so a resize frame and PLI arrive together.
	sess.sendDelay.Store(int64(40 * time.Millisecond))
	frames <- chrome.CapturedFrame{Width: 4, Height: 4, Data: make([]byte, 64), Timestamp: 20 * time.Millisecond}
	time.Sleep(10 * time.Millisecond)
	sess.sendDelay.Store(0)

	frames <- chrome.CapturedFrame{Width: 8, Height: 8, Data: make([]byte, 256), Timestamp: 50 * time.Millisecond}
	pliCh <- struct{}{}

	// Wait for P-frame (20ms) and combined resize/recovery keyframe (50ms).
	for range 2 {
		select {
		case <-sess.sentCh:
		case <-time.After(1500 * time.Millisecond):
			t.Fatal("timed out waiting for frames")
		}
	}
	time.Sleep(50 * time.Millisecond)
	close(frames)
	if err := <-done; err != nil {
		t.Fatalf("pumpCapturedFrames() error = %v", err)
	}
	if got := enc.RestartCount(); got != 2 {
		t.Fatalf("RestartCount() = %d, want 2 (1 initial + 1 combined resize/recovery)", got)
	}
	sess.mu.Lock()
	last := sess.sent[len(sess.sent)-1]
	sess.mu.Unlock()
	if last.Timestamp != 50*time.Millisecond || !last.KeyFrame {
		t.Fatalf("last sent = {ts:%v key:%v}, want {ts:50ms key:true}", last.Timestamp, last.KeyFrame)
	}
}

func TestPumpCapturedFramesIdlePNGPLIBurstAvoidsEncoderRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	sess := &stubVideoSession{sentCh: make(chan struct{}, 16)}
	enc := &restartSimEncoder{}
	frames := make(chan chrome.CapturedFrame, 8)
	pliCh := make(chan struct{}, 1)

	done := make(chan error, 1)
	go func() {
		done <- pumpCapturedFrames(ctx, framePump{
			sess:        sess,
			frames:      frames,
			enc:         enc,
			pliRequests: pliCh,
		})
	}()

	// Motion frame followed by idle lossless PNG.
	frames <- chrome.CapturedFrame{Width: 4, Height: 4, Data: make([]byte, 64), Timestamp: 10 * time.Millisecond}
	<-sess.sentCh
	pngPayload := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 9, 8, 7}
	frames <- chrome.CapturedFrame{Width: 4, Height: 4, PNG: pngPayload, Timestamp: 20 * time.Millisecond}
	<-sess.sentCh

	// Wait past the recent-PNG suppression window so the first PLI executes, then burst duplicates.
	time.Sleep(180 * time.Millisecond)
	for range 4 {
		select {
		case pliCh <- struct{}{}:
		default:
		}
		time.Sleep(15 * time.Millisecond)
	}
	select {
	case <-sess.sentCh:
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("timed out waiting for PNG PLI resend")
	}
	time.Sleep(200 * time.Millisecond)
	if got := sess.sentCount(); got != 3 {
		t.Fatalf("sentCount() after idle PNG PLI burst = %d, want 3 (no redundant PNG resend)", got)
	}

	if got := enc.encodeCalls.Load(); got != 1 {
		t.Fatalf("encodeCalls during idle PNG PLI burst = %d, want 1", got)
	}
	if got := enc.keyFrameReqs.Load(); got != 1 {
		t.Fatalf("keyFrameReqs during idle PNG PLI burst = %d, want 1", got)
	}

	// Next motion frame starts cleanly with a keyframe.
	frames <- chrome.CapturedFrame{Width: 4, Height: 4, Data: make([]byte, 64), Timestamp: 30 * time.Millisecond}
	<-sess.sentCh
	close(frames)
	if err := <-done; err != nil {
		t.Fatalf("pumpCapturedFrames() error = %v", err)
	}
	sess.mu.Lock()
	last := sess.sent[len(sess.sent)-1]
	sess.mu.Unlock()
	if last.Codec != string(media.CodecH264) || !last.KeyFrame {
		t.Fatalf("resumed motion packet = {Codec:%q KeyFrame:%v}, want h264 keyframe", last.Codec, last.KeyFrame)
	}
}

func TestPumpCapturedFramesRecordsMetricsAcrossMotionPNGAndRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	sess := &stubVideoSession{sentCh: make(chan struct{}, 16)}
	enc := &restartSimEncoder{}
	metrics := newPipelineMetrics()
	frames := make(chan chrome.CapturedFrame, 8)
	keyReqs := make(chan struct{}, 4)

	done := make(chan error, 1)
	go func() {
		done <- pumpCapturedFrames(ctx, framePump{
			sess:             sess,
			frames:           frames,
			enc:              enc,
			keyFrameRequests: keyReqs,
			metrics:          metrics,
		})
	}()

	// 1. Motion frame + mandatory motion keyframe recovery.
	frames <- chrome.CapturedFrame{
		Width:      4,
		Height:     4,
		Data:       make([]byte, 64),
		Timestamp:  10 * time.Millisecond,
		CapturedAt: time.Now().Add(-5 * time.Millisecond),
	}
	<-sess.sentCh
	keyReqs <- struct{}{}
	<-sess.sentCh

	// 2. Direct lossless PNG frame + mandatory lossless recovery.
	pngPayload := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 1, 2}
	frames <- chrome.CapturedFrame{
		Width:      4,
		Height:     4,
		PNG:        pngPayload,
		Timestamp:  20 * time.Millisecond,
		CapturedAt: time.Now().Add(-3 * time.Millisecond),
	}
	<-sess.sentCh
	keyReqs <- struct{}{}
	<-sess.sentCh

	close(frames)
	if err := <-done; err != nil {
		t.Fatalf("pumpCapturedFrames() error = %v", err)
	}

	snap := metrics.snapshot()
	if snap == nil {
		t.Fatal("metrics.snapshot() = nil")
	}
	if snap.FramesSent != 4 {
		t.Fatalf("FramesSent = %d, want 4", snap.FramesSent)
	}
	if snap.CodecFrames[string(media.CodecH264)] != 2 || snap.CodecFrames[string(media.CodecPNG)] != 2 {
		t.Fatalf("CodecFrames = %v, want h264=2 png=2", snap.CodecFrames)
	}
	if snap.CaptureWaitMs <= 0 || snap.EncodeMs <= 0 || snap.SendMs <= 0 {
		t.Fatalf("expected positive capture/encode/send timings, got %+v", snap)
	}
	if snap.QueueCapacity != 4 {
		t.Fatalf("QueueCapacity = %d, want 4", snap.QueueCapacity)
	}
}
