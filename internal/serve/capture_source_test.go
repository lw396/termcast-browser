package serve

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"sync"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
)

func TestSessionAdaptiveSetCaptureDiagnosticsMergesWithoutClobbering(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	adaptive := newSessionAdaptive(adaptiveSpec{
		codec:           media.CodecH264,
		feedbackEnabled: true,
		now:             func() time.Time { return now },
	})
	adaptive.observeSend(media.SendObservation{Width: 1280, Height: 720, SendDuration: time.Millisecond})

	adaptive.setCaptureDiagnostics(captureDiagnostics{targetFPS: 24, motionScale: 0.75})
	adaptive.setCaptureDiagnostics(captureDiagnostics{format: string(chrome.ScreencastFormatPNG)})

	status := protocol.SessionStatus{Codec: "h264"}
	adaptive.applyDiagnostics(&status)
	if status.Pipeline == nil {
		t.Fatal("applyDiagnostics() left Pipeline nil")
	}
	if status.Pipeline.CaptureFormat != "png" || status.Pipeline.TargetFPS != 24 || status.Pipeline.MotionScale != 0.75 {
		t.Fatalf("merged diagnostics = %+v, want format=png fps=24 scale=0.75", status.Pipeline)
	}

	adaptive.setCaptureDiagnostics(captureDiagnostics{targetFPS: 15})
	status2 := protocol.SessionStatus{Codec: "h264"}
	adaptive.applyDiagnostics(&status2)
	if status2.Pipeline.CaptureFormat != "png" || status2.Pipeline.TargetFPS != 15 || status2.Pipeline.MotionScale != 0.75 {
		t.Fatalf("subsequent partial update clobbered fields: %+v", status2.Pipeline)
	}
}

func TestCaptureSourceControllerStateTransitionsAndExclusions(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	readClock := func() time.Time { return now }

	if ctrl := newCaptureSourceController(captureSourceSpec{enabled: false}); ctrl != nil {
		t.Fatalf("disabled controller = %+v, want nil", ctrl)
	}
	if ctrl := newCaptureSourceController(captureSourceSpec{enabled: true, adaptive: nil}); ctrl != nil {
		t.Fatalf("controller without adaptive (raw) = %+v, want nil", ctrl)
	}

	adaptive := newSessionAdaptive(adaptiveSpec{
		codec:           media.CodecH264,
		feedbackEnabled: true,
		now:             readClock,
	})
	var changes []chrome.ScreencastFormat
	ctrl := newCaptureSourceController(captureSourceSpec{
		enabled:  true,
		adaptive: adaptive,
		onChange: func(f chrome.ScreencastFormat) { changes = append(changes, f) },
	})
	if ctrl == nil {
		t.Fatal("newCaptureSourceController() = nil")
	}
	if got := ctrl.format(); got != chrome.ScreencastFormatJPEG {
		t.Fatalf("initial format = %q, want jpeg", got)
	}

	// Anchored before fast feedback remains JPEG.
	if got := ctrl.setAnchored(true); got != chrome.ScreencastFormatJPEG {
		t.Fatalf("anchored without fast link = %q, want jpeg", got)
	}

	// Fast feedback while anchored switches to PNG.
	ts1 := adaptive.nextPacketTimestamp()
	now = now.Add(5 * time.Millisecond)
	adaptive.observeFeedback(protocol.NetworkFeedback{
		EchoTimestampNs: int64(ts1),
		FramesReceived:  1,
	})
	if got := ctrl.format(); got != chrome.ScreencastFormatPNG {
		t.Fatalf("anchored on fast link = %q, want png", got)
	}

	// Transport upgrade clears fast state and immediately reverts to JPEG.
	now = now.Add(20 * time.Millisecond)
	adaptive.onTransportUpgrade()
	if got := ctrl.format(); got != chrome.ScreencastFormatJPEG {
		t.Fatalf("post-upgrade format = %q, want jpeg", got)
	}

	// Post-upgrade fast feedback re-enables PNG while still anchored.
	ts2 := adaptive.nextPacketTimestamp()
	now = now.Add(4 * time.Millisecond)
	adaptive.observeFeedback(protocol.NetworkFeedback{
		EchoTimestampNs: int64(ts2),
		FramesReceived:  1,
	})
	if got := ctrl.format(); got != chrome.ScreencastFormatPNG {
		t.Fatalf("post-upgrade fast format = %q, want png", got)
	}

	// Anchor invalidation reverts to JPEG immediately.
	if got := ctrl.setAnchored(false); got != chrome.ScreencastFormatJPEG {
		t.Fatalf("unanchored format = %q, want jpeg", got)
	}

	// Re-anchor on fast link -> PNG, then reset() reverts to JPEG.
	if got := ctrl.setAnchored(true); got != chrome.ScreencastFormatPNG {
		t.Fatalf("re-anchored fast format = %q, want png", got)
	}
	if got := ctrl.reset(); got != chrome.ScreencastFormatJPEG {
		t.Fatalf("reset() format = %q, want jpeg", got)
	}

	want := []chrome.ScreencastFormat{
		chrome.ScreencastFormatPNG,
		chrome.ScreencastFormatJPEG,
		chrome.ScreencastFormatPNG,
		chrome.ScreencastFormatJPEG,
		chrome.ScreencastFormatPNG,
		chrome.ScreencastFormatJPEG,
	}
	if len(changes) != len(want) {
		t.Fatalf("format transitions = %v, want %v", changes, want)
	}
	for i := range want {
		if changes[i] != want[i] {
			t.Fatalf("transition[%d] = %q, want %q (all=%v)", i, changes[i], want[i], changes)
		}
	}
}

func TestCaptureSourceWiringLeavesRawAndNonTileDiffUntouched(t *testing.T) {
	rawWiring := newCaptureSourceWiring(sessionStream{
		adaptive: nil,
		tileDiff: false,
	})
	if rawWiring.ctrl != nil || rawWiring.formatCh != nil || rawWiring.resetCh != nil {
		t.Fatalf("raw wiring = %+v, want zero", rawWiring)
	}

	noTileAdaptive := newSessionAdaptive(adaptiveSpec{
		codec:           media.CodecH264,
		feedbackEnabled: true,
	})
	noTileWiring := newCaptureSourceWiring(sessionStream{
		adaptive: noTileAdaptive,
		tileDiff: false,
	})
	if noTileWiring.ctrl != nil || noTileWiring.formatCh != nil || noTileWiring.resetCh != nil {
		t.Fatalf("non-tile-diff wiring = %+v, want zero", noTileWiring)
	}
	noTileAdaptive.observeSend(media.SendObservation{Width: 640, Height: 360, SendDuration: time.Millisecond})
	status := protocol.SessionStatus{Codec: "h264"}
	noTileAdaptive.applyDiagnostics(&status)
	if status.Pipeline == nil || status.Pipeline.CaptureFormat != "" {
		t.Fatalf("non-tile-diff CaptureFormat = %+v, want empty", status.Pipeline)
	}
}

func recvVideoFrame[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-ctx.Done():
		var zero T
		t.Fatalf("timed out waiting for video frame (%v)", ctx.Err())
		return zero
	}
}

func waitFormatChange(t *testing.T, ctx context.Context, ch <-chan chrome.ScreencastFormat, want chrome.ScreencastFormat) {
	t.Helper()
	for {
		select {
		case got := <-ch:
			if got == want {
				return
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for format change %q", want)
		}
	}
}

func TestImpairedTransportLosslessPNGTileDiffFidelityFallbackAndResets(t *testing.T) {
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
	enc := &restartSimEncoder{}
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

	wiring := newCaptureSourceWiring(sessionStream{adaptive: adaptive, tileDiff: true})
	frames := make(chan chrome.CapturedFrame, 16)
	pliReqs := make(chan struct{}, 2)

	var wg sync.WaitGroup
	wg.Go(func() {
		_ = pumpCapturedFrames(ctx, framePump{
			sess:          hostSess,
			frames:        frames,
			enc:           enc,
			metrics:       metrics,
			adaptive:      adaptive,
			pliRequests:   pliReqs,
			captureSource: wiring.ctrl,
			captureResets: wiring.resetCh,
			statusInterval: 40 * time.Millisecond,
			tileDiff:      true,
			onStatusCheck: status.emitIfChanged,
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

	// Viewer receives video packets, decodes lossless PNG/Tile frames with MixedDecoderWithTileDiff,
	// and sends NetworkFeedback back over the impaired control channel.
	viewerDec := media.NewMixedDecoderWithTileDiff(&stubH264PassthroughDecoder{})
	t.Cleanup(func() { _ = viewerDec.Close() })

	type receivedVideo struct {
		codec    string
		keyFrame bool
		frame    *media.Frame
	}
	receivedCh := make(chan receivedVideo, 32)
	wg.Go(func() {
		for {
			pkt, err := viewerSess.RecvVideo(ctx)
			if err != nil {
				return
			}
			decoded, err := viewerDec.Decode(&media.EncodedPacket{
				Codec:     media.Codec(pkt.Codec),
				Data:      pkt.Data,
				Timestamp: pkt.Timestamp,
				KeyFrame:  pkt.KeyFrame,
			})
			if err == nil {
				receivedCh <- receivedVideo{codec: pkt.Codec, keyFrame: pkt.KeyFrame, frame: decoded}
			}
			fb := protocol.ControlMessage{
				Type: protocol.MessageTypeNetworkFeedback,
				NetworkFeedback: &protocol.NetworkFeedback{
					EchoTimestampNs: int64(pkt.Timestamp),
					BytesReceived:   uint64(len(pkt.Data)),
					FramesReceived:  1,
				},
			}
			wg.Go(func() {
				_ = viewerSess.SendControl(ctx, fb)
			})
		}
	})

	size := image.Pt(128, 128)
	bg := color.RGBA{R: 244, G: 246, B: 248, A: 255}
	selectionBlue := color.RGBA{R: 32, G: 96, B: 255, A: 255}
	crispRedText := color.RGBA{R: 224, G: 24, B: 32, A: 255}
	subtleHover := color.RGBA{R: 240, G: 244, B: 248, A: 255}
	fullScroll := color.RGBA{R: 20, G: 110, B: 60, A: 255}
	anchorPNG := encodeServeSolidPNG(t, size, bg)

	// 1. Send PNG anchor on healthy fast link -> switches capture format to PNG.
	frames <- chrome.CapturedFrame{Width: 128, Height: 128, PNG: anchorPNG, SourceFormat: chrome.ScreencastFormatPNG}
	pkt1 := recvVideoFrame(t, ctx, receivedCh)
	if pkt1.codec != string(media.CodecPNG) {
		t.Fatalf("pkt1 codec = %q, want png", pkt1.codec)
	}
	waitFormatChange(t, ctx, wiring.formatCh, chrome.ScreencastFormatPNG)
	waitForStatusMatch(t, ctx, viewerSess, func(s protocol.SessionStatus) bool {
		return s.LinkState == string(media.LinkStateFast) && s.Pipeline != nil && s.Pipeline.CaptureFormat == "png"
	})

	// 2. Localized text selection drag with sharp 1px colored strokes + subtle hover tint.
	selected := makeServeSolidRGBA(size, bg)
	canvas := rgbaCanvas{data: selected, width: 128}
	paintServeRect(canvas, image.Rect(6, 6, 42, 26), selectionBlue)
	paintServeRect(canvas, image.Rect(10, 10, 11, 22), crispRedText)
	paintServeRect(canvas, image.Rect(14, 10, 15, 22), color.RGBA{R: 255, G: 255, B: 255, A: 255})
	paintServeRect(canvas, image.Rect(44, 6, 56, 20), subtleHover)

	frames <- chrome.CapturedFrame{Width: 128, Height: 128, Data: selected, SourceFormat: chrome.ScreencastFormatPNG}
	pkt2 := recvVideoFrame(t, ctx, receivedCh)
	if pkt2.codec != string(media.CodecTile) {
		t.Fatalf("localized selection pkt codec = %q, want tile", pkt2.codec)
	}
	if !bytes.Equal(pkt2.frame.Data, selected) {
		t.Fatal("decoded localized PNG Tile Diff pixels did not match exact 4:4:4 RGBA source")
	}
	if got := enc.RestartCount(); got != 0 {
		t.Fatalf("ffmpeg RestartCount during localized PNG tile updates = %d, want 0", got)
	}

	// 3. Link leaves fast state (congestion) -> reverts capture to JPEG with ZERO ffmpeg restarts.
	pipe.setProfile(impairmentProfile{
		oneWayDelay:   50 * time.Millisecond,
		kbpsCap:       1500,
		queueDepth:    14,
		queueCapacity: 16,
	})
	// Trigger a localized update so impaired send/feedback drives BWE out of fast.
	hover2 := bytes.Clone(selected)
	paintServeRect(rgbaCanvas{data: hover2, width: 128}, image.Rect(6, 28, 30, 38), color.RGBA{R: 180, G: 40, B: 200, A: 255})
	frames <- chrome.CapturedFrame{Width: 128, Height: 128, Data: hover2, SourceFormat: chrome.ScreencastFormatJPEG}
	pkt3 := recvVideoFrame(t, ctx, receivedCh)
	if pkt3.codec != string(media.CodecTile) {
		t.Fatalf("congested localized pkt codec = %q, want tile (anchor preserved)", pkt3.codec)
	}
	waitFormatChange(t, ctx, wiring.formatCh, chrome.ScreencastFormatJPEG)
	waitForStatusMatch(t, ctx, viewerSess, func(s protocol.SessionStatus) bool {
		return s.LinkState != string(media.LinkStateFast) && s.Pipeline != nil && s.Pipeline.CaptureFormat == "jpeg"
	})
	if got := enc.RestartCount(); got != 0 {
		t.Fatalf("ffmpeg RestartCount after fast->congested format revert = %d, want 0", got)
	}

	// 4. Restore fast link via fresh fast feedback -> re-enables PNG, then full-viewport motion reverts to JPEG.
	pipe.setProfile(impairmentProfile{oneWayDelay: 2 * time.Millisecond, kbpsCap: 25000})
	adaptive.onTransportUpgrade()
	frames <- chrome.CapturedFrame{Width: 128, Height: 128, PNG: anchorPNG, SourceFormat: chrome.ScreencastFormatPNG}
	_ = recvVideoFrame(t, ctx, receivedCh)
	waitFormatChange(t, ctx, wiring.formatCh, chrome.ScreencastFormatPNG)

	frames <- chrome.CapturedFrame{Width: 128, Height: 128, Data: makeServeSolidRGBA(size, fullScroll), SourceFormat: chrome.ScreencastFormatPNG}
	pktScroll := recvVideoFrame(t, ctx, receivedCh)
	if pktScroll.codec != string(media.CodecH264) || !pktScroll.keyFrame {
		t.Fatalf("full-viewport scroll pkt = (%q, key=%v), want h264 keyframe", pktScroll.codec, pktScroll.keyFrame)
	}
	waitFormatChange(t, ctx, wiring.formatCh, chrome.ScreencastFormatJPEG)
	waitForStatusMatch(t, ctx, viewerSess, func(s protocol.SessionStatus) bool {
		return s.Pipeline != nil && s.Pipeline.CaptureFormat == "jpeg"
	})

	// 5. Re-anchor -> PNG, then capture lifecycle reset (tab switch / viewport resize) resets to JPEG & invalidates anchor.
	frames <- chrome.CapturedFrame{Width: 128, Height: 128, PNG: anchorPNG, SourceFormat: chrome.ScreencastFormatPNG}
	_ = recvVideoFrame(t, ctx, receivedCh)
	waitFormatChange(t, ctx, wiring.formatCh, chrome.ScreencastFormatPNG)

	wiring.onFormatReset(chrome.ScreencastFormatJPEG)
	waitFormatChange(t, ctx, wiring.formatCh, chrome.ScreencastFormatJPEG)
	waitForStatusMatch(t, ctx, viewerSess, func(s protocol.SessionStatus) bool {
		return s.Pipeline != nil && s.Pipeline.CaptureFormat == "jpeg"
	})
	// Next small frame after tab switch must encode via video (anchor was invalidated), not tile-composite onto old tab.
	frames <- chrome.CapturedFrame{Width: 128, Height: 128, Data: selected, SourceFormat: chrome.ScreencastFormatJPEG}
	pktPostReset := recvVideoFrame(t, ctx, receivedCh)
	if pktPostReset.codec != string(media.CodecH264) {
		t.Fatalf("post-reset frame codec = %q, want h264 (anchor must be invalidated)", pktPostReset.codec)
	}

	cancel()
	pipe.close()
	wg.Wait()
}

func TestPumpCapturedFramesPLIRecoveryResetsCaptureFormat(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	readClock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	adaptive := newSessionAdaptive(adaptiveSpec{
		codec:           media.CodecH264,
		feedbackEnabled: true,
		now:             readClock,
	})
	ts := adaptive.nextPacketTimestamp()
	clockMu.Lock()
	now = now.Add(4 * time.Millisecond)
	clockMu.Unlock()
	adaptive.observeFeedback(protocol.NetworkFeedback{
		EchoTimestampNs: int64(ts),
		FramesReceived:  1,
	})

	sess := &statusTestSession{queueCap: 16, ctrlCh: make(chan protocol.ControlMessage, 32)}
	enc := &restartSimEncoder{}
	metrics := newPipelineMetrics()
	status := newSessionStatusTracker(sessionStatusSpec{
		sess:            sess,
		codec:           media.CodecH264,
		enc:             enc,
		metrics:         metrics,
		adaptive:        adaptive,
		metricsInterval: 40 * time.Millisecond,
	})
	if err := status.emitInitial(ctx); err != nil {
		t.Fatalf("emitInitial() error = %v", err)
	}
	_ = recvStatusMessage(t, sess.ctrlCh)

	wiring := newCaptureSourceWiring(sessionStream{adaptive: adaptive, tileDiff: true})
	frames := make(chan chrome.CapturedFrame, 8)
	pliReqs := make(chan struct{}, 2)

	done := make(chan error, 1)
	go func() {
		done <- pumpCapturedFrames(ctx, framePump{
			sess:          sess,
			frames:        frames,
			enc:           enc,
			metrics:       metrics,
			adaptive:      adaptive,
			pliRequests:   pliReqs,
			captureSource: wiring.ctrl,
			captureResets: wiring.resetCh,
			tileDiff:      true,
			onStatusCheck: status.emitIfChanged,
		})
	}()

	size := image.Pt(128, 128)
	bg := color.RGBA{R: 30, G: 40, B: 50, A: 255}
	spot := color.RGBA{R: 250, G: 60, B: 80, A: 255}
	frames <- chrome.CapturedFrame{Width: 128, Height: 128, PNG: encodeServeSolidPNG(t, size, bg), SourceFormat: chrome.ScreencastFormatPNG}
	waitFormatChange(t, ctx, wiring.formatCh, chrome.ScreencastFormatPNG)

	// Localized tile update keeps PNG active, then PLI recovery resets capture format to JPEG.
	small := makeServeSolidRGBA(size, bg)
	paintServeRect(rgbaCanvas{data: small, width: 128}, image.Rect(4, 4, 24, 24), spot)
	frames <- chrome.CapturedFrame{Width: 128, Height: 128, Data: small, SourceFormat: chrome.ScreencastFormatPNG}
	for status.snapshot().Pipeline == nil || status.snapshot().Pipeline.FramesSent < 2 {
		time.Sleep(5 * time.Millisecond)
	}

	pliReqs <- struct{}{}
	waitFormatChange(t, ctx, wiring.formatCh, chrome.ScreencastFormatJPEG)
	if got := wiring.ctrl.format(); got != chrome.ScreencastFormatJPEG {
		t.Fatalf("format after PLI recovery = %q, want jpeg", got)
	}
	if got := status.snapshot().Pipeline.CaptureFormat; got != "jpeg" {
		t.Fatalf("Pipeline.CaptureFormat after PLI = %q, want jpeg", got)
	}

	close(frames)
	if err := <-done; err != nil {
		t.Fatalf("pumpCapturedFrames() error = %v", err)
	}
}

type stubH264PassthroughDecoder struct{}

func (d *stubH264PassthroughDecoder) Decode(pkt *media.EncodedPacket) (*media.Frame, error) {
	return &media.Frame{Width: 128, Height: 128, Stride: 128 * 4, Format: media.PixelFormatRGBA, Data: make([]byte, 128*128*4), Timestamp: pkt.Timestamp}, nil
}

func (d *stubH264PassthroughDecoder) Close() error { return nil }
