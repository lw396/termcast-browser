package serve

import (
	"context"
	"image/color"
	"sync"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
)

func TestScaleRGBABilinearUpscaleAndBufferReuse(t *testing.T) {
	// 2x2 source with distinct quadrant colors.
	srcData := []byte{
		255, 0, 0, 255, 0, 255, 0, 255,
		0, 0, 255, 255, 255, 255, 255, 255,
	}
	src := rgbaFrame{width: 2, height: 2, data: srcData}
	target := rgbaDims{width: 4, height: 4}

	buf := make([]byte, 0, 4*4*4)
	out := scaleRGBABilinear(buf, src, target)
	if len(out) != 4*4*4 {
		t.Fatalf("scaled len = %d, want %d", len(out), 4*4*4)
	}
	// Corners match the original quadrant colors.
	assertPixelNear(t, out, 4, 0, 0, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	assertPixelNear(t, out, 4, 3, 0, color.RGBA{R: 0, G: 255, B: 0, A: 255})
	assertPixelNear(t, out, 4, 0, 3, color.RGBA{R: 0, G: 0, B: 255, A: 255})
	assertPixelNear(t, out, 4, 3, 3, color.RGBA{R: 255, G: 255, B: 255, A: 255})

	// Second call reuses the provided backing slice without allocating.
	out2 := scaleRGBABilinear(out, src, target)
	if &out2[0] != &out[0] {
		t.Fatal("scaleRGBABilinear allocated a new buffer instead of reusing dst")
	}

	// Same-size input returns source data directly without copying.
	same := scaleRGBABilinear(out, src, rgbaDims{width: 2, height: 2})
	if &same[0] != &srcData[0] {
		t.Fatal("same-size scaleRGBABilinear did not return src data directly")
	}
}

func assertPixelNear(t *testing.T, rgba []byte, width, x, y int, want color.RGBA) {
	t.Helper()
	off := (y*width + x) * 4
	got := color.RGBA{R: rgba[off], G: rgba[off+1], B: rgba[off+2], A: rgba[off+3]}
	if absDiffU8(got.R, want.R) > 2 || absDiffU8(got.G, want.G) > 2 || absDiffU8(got.B, want.B) > 2 || absDiffU8(got.A, want.A) > 2 {
		t.Fatalf("pixel(%d,%d) = %+v, want near %+v", x, y, got, want)
	}
}

func absDiffU8(a, b uint8) uint8 {
	if a >= b {
		return a - b
	}
	return b - a
}

type motionScaleSpyEncoder struct {
	mu          sync.Mutex
	width       int
	height      int
	restarts    uint64
	encodedDims [][2]int
	profileHits int
}

func (e *motionScaleSpyEncoder) Encode(frame *media.Frame) (*media.EncodedPacket, error) {
	e.mu.Lock()
	if e.width != 0 && (e.width != frame.Width || e.height != frame.Height) {
		e.restarts++
	}
	e.width = frame.Width
	e.height = frame.Height
	e.encodedDims = append(e.encodedDims, [2]int{frame.Width, frame.Height})
	e.mu.Unlock()
	return &media.EncodedPacket{
		Codec:     media.CodecH264,
		Data:      []byte("h264"),
		Timestamp: frame.Timestamp,
		KeyFrame:  false,
	}, nil
}

func (e *motionScaleSpyEncoder) ApplyEncoderProfile(media.EncoderProfile) {
	e.mu.Lock()
	e.profileHits++
	e.mu.Unlock()
}

func (e *motionScaleSpyEncoder) RestartCount() uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.restarts
}

func (e *motionScaleSpyEncoder) Close() error { return nil }

func TestMotionScalingStepsAvoidFFmpegRestartsAndSlowLoopHysteresisBypass(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var clkMu sync.Mutex
	readClock := func() time.Time {
		clkMu.Lock()
		defer clkMu.Unlock()
		return now
	}

	sess := &stubVideoSession{sentCh: make(chan struct{}, 16)}
	enc := &motionScaleSpyEncoder{}
	adaptive := newSessionAdaptive(adaptiveSpec{
		codec:  media.CodecH264,
		width:  1280,
		height: 720,
		now:    readClock,
	})
	slowLoop := newSlowLoopController(slowLoopSpec{
		enc:      enc,
		adaptive: adaptive,
		metrics:  newPipelineMetrics(),
		quality:  media.QualityAuto,
		width:    1280,
		height:   720,
		ladderCfg: media.TierLadderConfig{
			Now:      readClock,
			DownHold: 5 * time.Second,
			UpHold:   5 * time.Second,
			Cooldown: 5 * time.Second,
		},
	})
	frames := make(chan chrome.CapturedFrame, 8)
	done := make(chan error, 1)
	go func() {
		done <- pumpCapturedFrames(ctx, framePump{
			sess:     sess,
			frames:   frames,
			enc:      enc,
			adaptive: adaptive,
			slowLoop: slowLoop,
		})
	}()

	sendFrame := func(w, h int, motionScaled bool, ts time.Duration) {
		t.Helper()
		frames <- chrome.CapturedFrame{
			Width:        w,
			Height:       h,
			Data:         make([]byte, w*h*4),
			MotionScaled: motionScaled,
			Timestamp:    ts,
		}
		select {
		case <-sess.sentCh:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for %dx%d frame", w, h)
		}
	}

	// 1.0 -> 0.75 -> 0.50 -> 1.0 full motion-scale transition with changing captured frame dimensions.
	adaptive.setCaptureDiagnostics(captureDiagnostics{motionScale: 1.0})
	sendFrame(1280, 720, false, 10*time.Millisecond)

	adaptive.setCaptureDiagnostics(captureDiagnostics{motionScale: 0.75})
	sendFrame(960, 540, true, 20*time.Millisecond)

	adaptive.setCaptureDiagnostics(captureDiagnostics{motionScale: 0.50})
	sendFrame(640, 360, true, 30*time.Millisecond)

	// Even an in-flight 0.50 frame arriving right after scale recovers to 1.0 must not restart encoder.
	adaptive.setCaptureDiagnostics(captureDiagnostics{motionScale: 1.0})
	sendFrame(640, 360, false, 35*time.Millisecond)
	sendFrame(1280, 720, false, 40*time.Millisecond)

	if got := enc.RestartCount(); got != 0 {
		t.Fatalf("encoder restarts across 1.0->0.75->0.50->1.0 motion scaling = %d, want 0", got)
	}
	enc.mu.Lock()
	profileHits := enc.profileHits
	dims := append([][2]int(nil), enc.encodedDims...)
	enc.mu.Unlock()
	if profileHits != 0 {
		t.Fatalf("slowLoop bypassed hysteresis with %d profile updates during motion scaling, want 0", profileHits)
	}
	for i, d := range dims {
		if d != [2]int{1280, 720} {
			t.Fatalf("encodedDims[%d] = %v, want [1280 720]", i, d)
		}
	}

	// Genuine viewport resize (not motion-scaled) MUST update encoder dimensions & viewport bitrate.
	sendFrame(800, 600, false, 50*time.Millisecond)
	close(frames)
	if err := <-done; err != nil {
		t.Fatalf("pumpCapturedFrames() error = %v", err)
	}
	if got := enc.RestartCount(); got != 1 {
		t.Fatalf("encoder restarts after genuine resize = %d, want 1", got)
	}
	enc.mu.Lock()
	finalHits := enc.profileHits
	lastDim := enc.encodedDims[len(enc.encodedDims)-1]
	enc.mu.Unlock()
	if lastDim != [2]int{800, 600} {
		t.Fatalf("post-resize encoded dim = %v, want [800 600]", lastDim)
	}
	if finalHits == 0 {
		t.Fatal("genuine viewport resize did not notify slowLoop.updateViewport")
	}

	// Confirm BWE viewport bounds tracked the genuine resize (800x600), not downscaled frames.
	_, wantMax := media.ViewportBWEBounds(800, 600)
	ts := adaptive.nextPacketTimestamp()
	clkMu.Lock()
	now = now.Add(4 * time.Millisecond)
	clkMu.Unlock()
	snap := adaptive.observeFeedback(protocol.NetworkFeedback{
		EchoTimestampNs: int64(ts),
		FramesReceived:  1,
	})
	if snap.EstimatedKbps > wantMax {
		t.Fatalf("post-resize BWE EstimatedKbps = %d, want <= %d (800x600 bound)", snap.EstimatedKbps, wantMax)
	}
}

func TestPNGWireBudgetAndWireDrainPacerOnConstrainedLinks(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	adaptive := newSessionAdaptive(adaptiveSpec{
		codec:  media.CodecH264,
		width:  1600,
		height: 944,
		now:    func() time.Time { return now },
	})

	// Before first feedback, large HiDPI PNGs are gated while small PNGs pass.
	if !pngFitsWireBudget(64*1024, adaptive) {
		t.Fatal("small 64KB PNG before feedback should fit wire budget")
	}
	if pngFitsWireBudget(600*1024, adaptive) {
		t.Fatal("oversized 600KB PNG before feedback should be gated")
	}

	// Slow hotspot (~1500 kbps): 750KB PNG (~4000ms) is gated; 40KB PNG (~213ms) fits.
	ts := adaptive.nextPacketTimestamp()
	now = now.Add(100 * time.Millisecond)
	adaptive.observeFeedback(protocol.NetworkFeedback{
		EchoTimestampNs: int64(ts),
		BytesReceived:   18750,
		FramesReceived:  1,
		WindowMs:        100,
	})
	if pngFitsWireBudget(750*1024, adaptive) {
		t.Fatal("750KB PNG on 1500kbps hotspot must not fit wire budget")
	}
	if !pngFitsWireBudget(40*1024, adaptive) {
		t.Fatal("40KB PNG on 1500kbps hotspot should still fit wire budget")
	}
	if canRequestTileAnchor(adaptive) {
		t.Fatal("canRequestTileAnchor should be false on non-fast link")
	}

	// Wire drain pacer coalesces stale queued frames while backlog drains on non-fast link.
	pacer := wireDrainPacer{now: func() time.Time { return now }}
	pacer.recordSent(60*1024, adaptive) // ~320ms > 150ms target backlog
	ch := make(chan chrome.CapturedFrame, 4)
	ch <- chrome.CapturedFrame{Width: 1600, Height: 944, Timestamp: 20 * time.Millisecond}
	ch <- chrome.CapturedFrame{Width: 1600, Height: 944, Timestamp: 30 * time.Millisecond}
	got, ok := pacer.waitAndCoalesce(t.Context(), ch, chrome.CapturedFrame{Width: 1600, Height: 944, Timestamp: 10 * time.Millisecond}, adaptive)
	if !ok || got.Timestamp != 30*time.Millisecond {
		t.Fatalf("waitAndCoalesce() = (%v, %v), want latest timestamp 30ms", got.Timestamp, ok)
	}

	// Fast LAN link (~16 Mbps): large 750KB PNG fits budget (~375ms) and tile anchors are allowed.
	adaptive.onTransportUpgrade()
	ts2 := adaptive.nextPacketTimestamp()
	now = now.Add(3 * time.Millisecond)
	adaptive.observeFeedback(protocol.NetworkFeedback{
		EchoTimestampNs: int64(ts2),
		BytesReceived:   200000,
		FramesReceived:  1,
		WindowMs:        100,
	})
	if !pngFitsWireBudget(750*1024, adaptive) {
		t.Fatal("750KB PNG on fast LAN link should fit wire budget")
	}
	if !canRequestTileAnchor(adaptive) {
		t.Fatal("canRequestTileAnchor should be true on fast LAN link")
	}
}
