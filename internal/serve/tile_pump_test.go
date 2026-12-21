package serve

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/transport"
)

type rgbaCanvas struct {
	data  []byte
	width int
}

func makeServeSolidRGBA(size image.Point, c color.RGBA) []byte {
	data := make([]byte, size.X*size.Y*4)
	for i := 0; i < len(data); i += 4 {
		data[i] = c.R
		data[i+1] = c.G
		data[i+2] = c.B
		data[i+3] = c.A
	}
	return data
}

func paintServeRect(canvas rgbaCanvas, rect image.Rectangle, c color.RGBA) {
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		for x := rect.Min.X; x < rect.Max.X; x++ {
			off := (y*canvas.width + x) * 4
			canvas.data[off] = c.R
			canvas.data[off+1] = c.G
			canvas.data[off+2] = c.B
			canvas.data[off+3] = c.A
		}
	}
}

func encodeServeSolidPNG(t *testing.T, size image.Point, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, size.X, size.Y))
	copy(img.Pix, makeServeSolidRGBA(size, c))
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode() error = %v", err)
	}
	return buf.Bytes()
}

func TestPumpCapturedFramesTileDiffBypassAndVideoModeSwitch(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	sess := &stubVideoSession{sentCh: make(chan struct{}, 16)}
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
			tileDiff:         true,
		})
	}()

	size := image.Pt(128, 128)
	bg := color.RGBA{R: 30, G: 60, B: 90, A: 255}
	spot := color.RGBA{R: 230, G: 25, B: 75, A: 255}
	full := color.RGBA{R: 245, G: 130, B: 49, A: 255}
	pngBytes := encodeServeSolidPNG(t, size, bg)

	// 1. Initial motion frame before any PNG anchor goes through video encoder.
	frames <- chrome.CapturedFrame{Width: 128, Height: 128, Data: makeServeSolidRGBA(size, bg), Timestamp: 10 * time.Millisecond}
	<-sess.sentCh
	if got := enc.encodeCalls.Load(); got != 1 {
		t.Fatalf("encodeCalls after initial motion = %d, want 1", got)
	}

	// 2. Idle lossless PNG frame establishes synchronized anchor without calling video encoder.
	frames <- chrome.CapturedFrame{Width: 128, Height: 128, PNG: pngBytes, Timestamp: 20 * time.Millisecond}
	<-sess.sentCh
	if got := enc.encodeCalls.Load(); got != 1 {
		t.Fatalf("encodeCalls after PNG anchor = %d, want 1", got)
	}

	// 3. Localized change (1 of 4 tiles = 25% <= 35%) transmits CodecTile and bypasses video encoder.
	small := makeServeSolidRGBA(size, bg)
	paintServeRect(rgbaCanvas{data: small, width: 128}, image.Rect(8, 8, 24, 24), spot)
	frames <- chrome.CapturedFrame{Width: 128, Height: 128, Data: small, Timestamp: 30 * time.Millisecond}
	<-sess.sentCh
	if got := enc.encodeCalls.Load(); got != 1 {
		t.Fatalf("localized update called lossy encoder (encodeCalls=%d), want 1", got)
	}

	// 4. Large-area motion (>35%) switches cleanly back to video encoder with a fresh keyframe.
	frames <- chrome.CapturedFrame{Width: 128, Height: 128, Data: makeServeSolidRGBA(size, full), Timestamp: 40 * time.Millisecond}
	<-sess.sentCh
	if got := enc.encodeCalls.Load(); got != 2 {
		t.Fatalf("encodeCalls after large motion = %d, want 2", got)
	}
	if got := enc.keyFrameReqs.Load(); got != 1 {
		t.Fatalf("keyFrameReqs on tile->video switch = %d, want 1", got)
	}

	// 5. Subsequent small update while unanchored continues on video until next PNG anchor.
	frames <- chrome.CapturedFrame{Width: 128, Height: 128, Data: small, Timestamp: 50 * time.Millisecond}
	<-sess.sentCh
	if got := enc.encodeCalls.Load(); got != 3 {
		t.Fatalf("encodeCalls while unanchored = %d, want 3", got)
	}

	close(frames)
	if err := <-done; err != nil {
		t.Fatalf("pumpCapturedFrames() error = %v", err)
	}

	sess.mu.Lock()
	sent := append([]transport.VideoPacket(nil), sess.sent...)
	sess.mu.Unlock()
	if len(sent) != 5 {
		t.Fatalf("sent %d packets, want 5", len(sent))
	}
	if sent[0].Codec != string(media.CodecH264) ||
		sent[1].Codec != string(media.CodecPNG) ||
		sent[2].Codec != string(media.CodecTile) ||
		sent[3].Codec != string(media.CodecH264) || !sent[3].KeyFrame ||
		sent[4].Codec != string(media.CodecH264) {
		t.Fatalf("unexpected packet sequence: [%s, %s, %s, %s(key=%v), %s]",
			sent[0].Codec, sent[1].Codec, sent[2].Codec, sent[3].Codec, sent[3].KeyFrame, sent[4].Codec)
	}

	// Verify Viewer MixedDecoderWithTileDiff decodes PNG + Tile cleanly into exact pixels.
	dec := media.NewMixedDecoderWithTileDiff(media.NewRawDecoder())
	t.Cleanup(func() { _ = dec.Close() })
	if _, err := dec.Decode(&media.EncodedPacket{Codec: media.CodecPNG, Data: sent[1].Data, KeyFrame: true}); err != nil {
		t.Fatalf("Decode(png) error = %v", err)
	}
	gotTile, err := dec.Decode(&media.EncodedPacket{Codec: media.CodecTile, Data: sent[2].Data})
	if err != nil {
		t.Fatalf("Decode(tile) error = %v", err)
	}
	if !bytes.Equal(gotTile.Data, small) {
		t.Fatal("decoded tile packet from pump did not match exact RGBA pixels")
	}
}

func TestPumpCapturedFramesTileDiffPLIRecoversWithFullKeyFrame(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	sess := &stubVideoSession{sentCh: make(chan struct{}, 8)}
	enc := &countingLossyEncoder{}
	frames := make(chan chrome.CapturedFrame)
	pliReqs := make(chan struct{})

	done := make(chan error, 1)
	go func() {
		done <- pumpCapturedFrames(ctx, framePump{
			sess:        sess,
			frames:      frames,
			enc:         enc,
			pliRequests: pliReqs,
			tileDiff:    true,
		})
	}()

	size := image.Pt(128, 128)
	bg := color.RGBA{R: 10, G: 20, B: 30, A: 255}
	spot := color.RGBA{R: 250, G: 250, B: 0, A: 255}
	frames <- chrome.CapturedFrame{Width: 128, Height: 128, PNG: encodeServeSolidPNG(t, size, bg), Timestamp: 10 * time.Millisecond}
	<-sess.sentCh

	// Duplicate in-flight PLI immediately after fresh PNG is suppressed and preserves the tile anchor.
	pliReqs <- struct{}{}

	small := makeServeSolidRGBA(size, bg)
	paintServeRect(rgbaCanvas{data: small, width: 128}, image.Rect(0, 0, 20, 20), spot)
	frames <- chrome.CapturedFrame{Width: 128, Height: 128, Data: small, Timestamp: 20 * time.Millisecond}
	<-sess.sentCh

	// PLI while in tile mode invalidates tile anchor and sends a full video keyframe.
	pliReqs <- struct{}{}
	<-sess.sentCh

	close(frames)
	if err := <-done; err != nil {
		t.Fatalf("pumpCapturedFrames() error = %v", err)
	}

	sess.mu.Lock()
	sent := append([]transport.VideoPacket(nil), sess.sent...)
	sess.mu.Unlock()
	if len(sent) != 3 {
		t.Fatalf("sent %d packets, want 3", len(sent))
	}
	if sent[1].Codec != string(media.CodecTile) {
		t.Fatalf("sent[1].Codec = %q, want tile (suppressed PLI must not invalidate tile anchor)", sent[1].Codec)
	}
	if sent[2].Codec != string(media.CodecH264) || !sent[2].KeyFrame {
		t.Fatalf("PLI recovery packet = {Codec:%q KeyFrame:%v}, want h264 keyframe", sent[2].Codec, sent[2].KeyFrame)
	}
}

func TestPumpCapturedFramesTileDiffRecordsPipelineMetricsAndNoFalseBitrateStepDown(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	const frameW, frameH = 512, 512
	sess := &delayedVideoSession{stubVideoSession: stubVideoSession{sentCh: make(chan struct{}, 16)}}
	enc := &restartSimEncoder{bitrateKbps: 711, restartDelay: 60 * time.Millisecond}
	ctrl := media.NewBitrateController(media.BitrateConfig{
		CongestionSamples:  2,
		SlowSendThreshold:  40 * time.Millisecond,
		StepDownCooldown:   50 * time.Millisecond,
		RestartGracePeriod: 150 * time.Millisecond,
	}, frameW, frameH)
	initialKbps := ctrl.TargetKbps()
	metrics := newPipelineMetrics()
	frames := make(chan chrome.CapturedFrame, 8)

	done := make(chan error, 1)
	go func() {
		done <- pumpCapturedFrames(ctx, framePump{
			sess:        sess,
			frames:      frames,
			enc:         enc,
			bitrateCtrl: ctrl,
			metrics:     metrics,
			tileDiff:    true,
		})
	}()

	frameSize := image.Pt(frameW, frameH)
	bg := color.RGBA{R: 15, G: 30, B: 45, A: 255}
	spot := color.RGBA{R: 220, G: 50, B: 50, A: 255}
	full := color.RGBA{R: 50, G: 200, B: 80, A: 255}

	// 1. PNG anchor establishes tile mode.
	frames <- chrome.CapturedFrame{
		Width:      frameW,
		Height:     frameH,
		PNG:        encodeServeSolidPNG(t, frameSize, bg),
		Timestamp:  10 * time.Millisecond,
		CapturedAt: time.Now().Add(-3 * time.Millisecond),
	}
	<-sess.sentCh

	// 2. Small update encodes as CodecTile and records tile metrics.
	small := makeServeSolidRGBA(frameSize, bg)
	paintServeRect(rgbaCanvas{data: small, width: frameW}, image.Rect(4, 4, 24, 24), spot)
	frames <- chrome.CapturedFrame{
		Width:      frameW,
		Height:     frameH,
		Data:       small,
		Timestamp:  20 * time.Millisecond,
		CapturedAt: time.Now().Add(-4 * time.Millisecond),
	}
	<-sess.sentCh

	// 3. Large update switches back to video with keyframe; slow restart/burst must not step down bitrate.
	sess.sendDelay.Store(int64(50 * time.Millisecond))
	frames <- chrome.CapturedFrame{
		Width:      frameW,
		Height:     frameH,
		Data:       makeServeSolidRGBA(frameSize, full),
		Timestamp:  30 * time.Millisecond,
		CapturedAt: time.Now().Add(-2 * time.Millisecond),
	}
	<-sess.sentCh
	frames <- chrome.CapturedFrame{
		Width:      frameW,
		Height:     frameH,
		Data:       makeServeSolidRGBA(frameSize, full),
		Timestamp:  40 * time.Millisecond,
		CapturedAt: time.Now().Add(-2 * time.Millisecond),
	}
	<-sess.sentCh

	close(frames)
	if err := <-done; err != nil {
		t.Fatalf("pumpCapturedFrames() error = %v", err)
	}

	if got := ctrl.TargetKbps(); got != initialKbps {
		t.Fatalf("TargetKbps() after tile->video keyframe switch = %d, want %d (no congestion step-down)", got, initialKbps)
	}

	snap := metrics.snapshot()
	if snap == nil {
		t.Fatal("metrics.snapshot() = nil")
	}
	if snap.FramesSent != 4 {
		t.Fatalf("FramesSent = %d, want 4", snap.FramesSent)
	}
	if snap.CodecFrames[string(media.CodecPNG)] != 1 ||
		snap.CodecFrames[string(media.CodecTile)] != 1 ||
		snap.CodecFrames[string(media.CodecH264)] != 2 {
		t.Fatalf("CodecFrames = %v, want png=1 tile=1 h264=2", snap.CodecFrames)
	}
	if snap.CaptureWaitMs <= 0 || snap.EncodeMs <= 0 || snap.SendMs <= 0 {
		t.Fatalf("expected positive capture/encode/send timings, got %+v", snap)
	}
}

func TestPumpCapturedFramesTileDropInvalidatesAnchorAndRecoversWithKeyFrame(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	sess := &stubVideoSession{sentCh: make(chan struct{}, 16)}
	enc := &restartSimEncoder{}
	frames := make(chan chrome.CapturedFrame, 8)

	done := make(chan error, 1)
	go func() {
		done <- pumpCapturedFrames(ctx, framePump{
			sess:     sess,
			frames:   frames,
			enc:      enc,
			tileDiff: true,
		})
	}()

	size := image.Pt(128, 128)
	bg := color.RGBA{R: 12, G: 24, B: 36, A: 255}
	spot := color.RGBA{R: 240, G: 180, B: 20, A: 255}
	frames <- chrome.CapturedFrame{Width: 128, Height: 128, PNG: encodeServeSolidPNG(t, size, bg), Timestamp: 10 * time.Millisecond}
	<-sess.sentCh

	// Drop occurs on a CodecTile frame: tile anchor must invalidate and drop recovery must emit a video keyframe.
	sess.dropped.Add(1)
	small := makeServeSolidRGBA(size, bg)
	paintServeRect(rgbaCanvas{data: small, width: 128}, image.Rect(0, 0, 20, 20), spot)
	frames <- chrome.CapturedFrame{Width: 128, Height: 128, Data: small, Timestamp: 20 * time.Millisecond}
	<-sess.sentCh

	select {
	case <-sess.sentCh:
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("timed out waiting for recovery keyframe after tile drop")
	}

	close(frames)
	if err := <-done; err != nil {
		t.Fatalf("pumpCapturedFrames() error = %v", err)
	}

	sess.mu.Lock()
	sent := append([]transport.VideoPacket(nil), sess.sent...)
	sess.mu.Unlock()
	if len(sent) != 3 {
		t.Fatalf("sent %d packets, want 3", len(sent))
	}
	if sent[1].Codec != string(media.CodecTile) {
		t.Fatalf("sent[1].Codec = %q, want tile", sent[1].Codec)
	}
	if sent[2].Codec != string(media.CodecH264) || !sent[2].KeyFrame {
		t.Fatalf("drop recovery packet = {Codec:%q KeyFrame:%v}, want h264 keyframe", sent[2].Codec, sent[2].KeyFrame)
	}
}

func TestPumpCapturedFramesRequestsAnchorOnSustainedSmallMotion(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	sess := &stubVideoSession{sentCh: make(chan struct{}, 16)}
	enc := &countingLossyEncoder{}
	frames := make(chan chrome.CapturedFrame)
	anchorReqs := make(chan struct{}, 4)

	done := make(chan error, 1)
	go func() {
		done <- pumpCapturedFrames(ctx, framePump{
			sess:           sess,
			frames:         frames,
			enc:            enc,
			anchorRequests: anchorReqs,
			tileDiff:       true,
		})
	}()

	size := image.Pt(128, 128)
	bg := color.RGBA{R: 30, G: 60, B: 90, A: 255}

	// Large motion frames must not request an anchor.
	for i := range 4 {
		c := color.RGBA{R: uint8(40 + i*50), G: 80, B: 120, A: 255}
		frames <- chrome.CapturedFrame{Width: 128, Height: 128, Data: makeServeSolidRGBA(size, c), Timestamp: time.Duration(i+1) * time.Millisecond}
		<-sess.sentCh
	}
	select {
	case <-anchorReqs:
		t.Fatal("unexpected anchor request during large full-frame motion")
	default:
	}

	// Sustained localized small changes (1 of 4 tiles = 25% <= 35%) trigger an anchor request.
	frames <- chrome.CapturedFrame{Width: 128, Height: 128, Data: makeServeSolidRGBA(size, bg), Timestamp: 10 * time.Millisecond}
	<-sess.sentCh
	for i := range 3 {
		small := makeServeSolidRGBA(size, bg)
		paintServeRect(rgbaCanvas{data: small, width: 128}, image.Rect(4, 4, 20, 20), color.RGBA{R: uint8(100 + i*40), G: 20, B: 20, A: 255})
		frames <- chrome.CapturedFrame{Width: 128, Height: 128, Data: small, Timestamp: time.Duration(20+i) * time.Millisecond}
		<-sess.sentCh
	}
	select {
	case <-anchorReqs:
	case <-time.After(time.Second):
		t.Fatal("expected anchor request after sustained small-area motion")
	}

	close(frames)
	if err := <-done; err != nil {
		t.Fatalf("pumpCapturedFrames() error = %v", err)
	}
}

