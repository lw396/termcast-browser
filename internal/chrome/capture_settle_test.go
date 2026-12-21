package chrome_test

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/protocol"
)

func TestScreencastHiDPISettlePublishesRetinaScreenshotAfterIdle(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	fake := newFakeCDPServer(t, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	fake.screenshotPNG = encodeSolidPNG(t, image.Pt(800, 440), color.RGBA{R: 25, G: 180, B: 90, A: 255})

	client := chrome.NewClient(fake.srv.URL)
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}
	if err := client.SetViewport(ctx, protocol.ResizeEvent{Width: 400, Height: 220, DeviceScaleFactor: 2}); err != nil {
		t.Fatalf("SetViewport() error = %v", err)
	}

	frames, err := client.StartCaptureWithOptions(ctx, chrome.CaptureOptions{
		FirstFrameFallback: 2 * time.Second,
		HiDPISettleDelay:   80 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("StartCaptureWithOptions() error = %v", err)
	}
	<-fake.startCh

	// Simulate Linux headless Chrome emitting a 1x CSS-sized screencast frame at dpr=2.
	fake.sendSizedScreencastFrame(t, ctx, fakeScreencastSpec{
		seq:       1,
		imgSize:   image.Pt(400, 220),
		metaSize:  image.Pt(400, 220),
		fillColor: color.RGBA{R: 200, G: 40, B: 40, A: 255},
	})
	<-fake.ackCh

	select {
	case first := <-frames:
		if first.Width != 400 || first.Height != 220 {
			t.Fatalf("first screencast frame = %dx%d, want 400x220", first.Width, first.Height)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial 1x screencast frame")
	}

	// After HiDPISettleDelay with no further screencast frames, a full 2x Retina screenshot is published.
	select {
	case settled := <-frames:
		if settled.Width != 800 || settled.Height != 440 {
			t.Fatalf("settled frame = %dx%d, want 800x440 Retina screenshot", settled.Width, settled.Height)
		}
		got := sampleCenterColor(settled)
		if got.R != 25 || got.G != 180 || got.B != 90 {
			t.Fatalf("settled frame color = (%d,%d,%d), want (25,180,90)", got.R, got.G, got.B)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for HiDPI settle Retina frame")
	}

	// No extra settle screenshot fires while page stays idle.
	select {
	case extra := <-frames:
		t.Fatalf("unexpected duplicate settle frame %dx%d", extra.Width, extra.Height)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestScreencastHiDPISettleSkipsWhenPhysicalFrameAlreadyDelivered(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	fake := newFakeCDPServer(t, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	fake.screenshotPNG = encodeSolidPNG(t, image.Pt(800, 440), color.RGBA{R: 25, G: 180, B: 90, A: 255})

	client := chrome.NewClient(fake.srv.URL)
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}
	if err := client.SetViewport(ctx, protocol.ResizeEvent{Width: 400, Height: 220, DeviceScaleFactor: 2}); err != nil {
		t.Fatalf("SetViewport() error = %v", err)
	}

	frames, err := client.StartCaptureWithOptions(ctx, chrome.CaptureOptions{
		FirstFrameFallback: 2 * time.Second,
		HiDPISettleDelay:   60 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("StartCaptureWithOptions() error = %v", err)
	}
	<-fake.startCh

	fake.sendSizedScreencastFrame(t, ctx, fakeScreencastSpec{
		seq:       1,
		imgSize:   image.Pt(800, 440),
		metaSize:  image.Pt(400, 220),
		fillColor: color.RGBA{R: 20, G: 90, B: 220, A: 255},
	})
	<-fake.ackCh

	select {
	case first := <-frames:
		if first.Width != 800 || first.Height != 440 {
			t.Fatalf("first frame = %dx%d, want 800x440", first.Width, first.Height)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for physical HiDPI frame")
	}

	select {
	case extra := <-frames:
		t.Fatalf("unexpected settle frame %dx%d when physical frame already delivered", extra.Width, extra.Height)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestScreencastSettledIsolatedRepaintStaysRetinaAndBurstResumesStreaming(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	fake := newFakeCDPServer(t, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	fake.screenshotPNG = encodeSolidPNG(t, image.Pt(800, 440), color.RGBA{R: 25, G: 180, B: 90, A: 255})

	client := chrome.NewClient(fake.srv.URL)
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}
	if err := client.SetViewport(ctx, protocol.ResizeEvent{Width: 400, Height: 220, DeviceScaleFactor: 2}); err != nil {
		t.Fatalf("SetViewport() error = %v", err)
	}

	frames, err := client.StartCaptureWithOptions(ctx, chrome.CaptureOptions{
		FirstFrameFallback: 2 * time.Second,
		HiDPISettleDelay:   60 * time.Millisecond,
		HiDPIBurstWindow:   60 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("StartCaptureWithOptions() error = %v", err)
	}
	<-fake.startCh

	// Initial 1x frame -> settles to 2x Retina.
	fake.sendSizedScreencastFrame(t, ctx, fakeScreencastSpec{
		seq:       1,
		imgSize:   image.Pt(400, 220),
		metaSize:  image.Pt(400, 220),
		fillColor: color.RGBA{R: 200, G: 40, B: 40, A: 255},
	})
	<-fake.ackCh
	<-frames // initial 400x220
	settled := <-frames
	if settled.Width != 800 || settled.Height != 440 {
		t.Fatalf("initial settled = %dx%d, want 800x440", settled.Width, settled.Height)
	}

	// Duplicate identical 1x frame must be suppressed completely.
	fake.sendSizedScreencastFrame(t, ctx, fakeScreencastSpec{
		seq:       2,
		imgSize:   image.Pt(400, 220),
		metaSize:  image.Pt(400, 220),
		fillColor: color.RGBA{R: 200, G: 40, B: 40, A: 255},
	})
	<-fake.ackCh
	select {
	case dup := <-frames:
		t.Fatalf("duplicate screencast frame was published (%dx%d), want suppressed", dup.Width, dup.Height)
	case <-time.After(120 * time.Millisecond):
	}

	// Isolated changed repaint (e.g. blinking cursor) stays at 2x Retina without flashing 1x.
	fake.screenshotPNG = encodeSolidPNG(t, image.Pt(800, 440), color.RGBA{R: 40, G: 120, B: 210, A: 255})
	fake.sendSizedScreencastFrame(t, ctx, fakeScreencastSpec{
		seq:       3,
		imgSize:   image.Pt(400, 220),
		metaSize:  image.Pt(400, 220),
		fillColor: color.RGBA{R: 180, G: 60, B: 40, A: 255},
	})
	<-fake.ackCh
	select {
	case refreshed := <-frames:
		if refreshed.Width != 800 || refreshed.Height != 440 {
			t.Fatalf("isolated repaint flashed %dx%d, want steady 800x440 Retina refresh", refreshed.Width, refreshed.Height)
		}
		got := sampleCenterColor(refreshed)
		if got.R != 40 || got.G != 120 || got.B != 210 {
			t.Fatalf("refreshed Retina color = (%d,%d,%d), want (40,120,210)", got.R, got.G, got.B)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for steady Retina refresh on isolated repaint")
	}

	// Rapid burst (2 changed frames within burst window, like scrolling) exits settled mode immediately.
	fake.sendSizedScreencastFrame(t, ctx, fakeScreencastSpec{
		seq:       4,
		imgSize:   image.Pt(400, 220),
		metaSize:  image.Pt(400, 220),
		fillColor: color.RGBA{R: 100, G: 100, B: 100, A: 255},
	})
	<-fake.ackCh
	fake.sendSizedScreencastFrame(t, ctx, fakeScreencastSpec{
		seq:       5,
		imgSize:   image.Pt(400, 220),
		metaSize:  image.Pt(400, 220),
		fillColor: color.RGBA{R: 120, G: 120, B: 120, A: 255},
	})
	<-fake.ackCh
	select {
	case burst := <-frames:
		if burst.Width != 400 || burst.Height != 220 {
			t.Fatalf("scroll burst frame = %dx%d, want immediate 400x220 streaming", burst.Width, burst.Height)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for immediate 1x streaming on rapid burst")
	}
}

func TestScreencastIdleLosslessEmitsRawPNGAfterSettle(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	losslessPNG := encodeSolidPNG(t, image.Pt(320, 240), color.RGBA{R: 15, G: 210, B: 95, A: 255})
	fake := newFakeCDPServer(t, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	fake.screenshotPNG = losslessPNG

	client := chrome.NewClient(fake.srv.URL)
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}
	if err := client.SetViewport(ctx, protocol.ResizeEvent{Width: 320, Height: 240, DeviceScaleFactor: 1}); err != nil {
		t.Fatalf("SetViewport() error = %v", err)
	}

	frames, err := client.StartCaptureWithOptions(ctx, chrome.CaptureOptions{
		FirstFrameFallback: 2 * time.Second,
		IdleLossless:       true,
		IdleLosslessDelay:  60 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("StartCaptureWithOptions() error = %v", err)
	}
	<-fake.startCh

	fake.sendSizedScreencastFrame(t, ctx, fakeScreencastSpec{
		seq:       1,
		imgSize:   image.Pt(320, 240),
		metaSize:  image.Pt(320, 240),
		fillColor: color.RGBA{R: 200, G: 40, B: 40, A: 255},
	})
	<-fake.ackCh

	select {
	case motion := <-frames:
		if len(motion.PNG) != 0 || len(motion.Data) == 0 {
			t.Fatalf("motion frame expected RGBA data without PNG, got len(Data)=%d len(PNG)=%d", len(motion.Data), len(motion.PNG))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial motion frame")
	}

	select {
	case settled := <-frames:
		if settled.Width != 320 || settled.Height != 240 {
			t.Fatalf("settled PNG dims = %dx%d, want 320x240", settled.Width, settled.Height)
		}
		if !bytes.Equal(settled.PNG, losslessPNG) {
			t.Fatalf("settled PNG bytes mismatch (got %d bytes, want %d bytes)", len(settled.PNG), len(losslessPNG))
		}
		if len(settled.Data) != 0 {
			t.Fatalf("settled lossless PNG frame unexpectedly decoded RGBA on server (%d bytes)", len(settled.Data))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for idle lossless PNG frame")
	}

	select {
	case extra := <-frames:
		t.Fatalf("unexpected duplicate idle PNG frame %dx%d", extra.Width, extra.Height)
	case <-time.After(120 * time.Millisecond):
	}
}

func TestScreencastIdleLosslessCancelsStaleInFlightScreenshotOnUpdate(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	stalePNG := encodeSolidPNG(t, image.Pt(320, 240), color.RGBA{R: 255, G: 0, B: 0, A: 255})
	freshPNG := encodeSolidPNG(t, image.Pt(320, 240), color.RGBA{R: 0, G: 255, B: 0, A: 255})

	started := make(chan struct{}, 2)
	releaseFirst := make(chan struct{})
	var shotNum atomic.Int32

	fake := newFakeCDPServer(t, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	fake.onScreenshot = func(shotCtx context.Context, _ string) []byte {
		n := shotNum.Add(1)
		if n == 1 {
			started <- struct{}{}
			select {
			case <-releaseFirst:
			case <-shotCtx.Done():
			}
			return stalePNG
		}
		return freshPNG
	}

	client := chrome.NewClient(fake.srv.URL)
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}
	frames, err := client.StartCaptureWithOptions(ctx, chrome.CaptureOptions{
		FirstFrameFallback: 2 * time.Second,
		IdleLossless:       true,
		IdleLosslessDelay:  50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("StartCaptureWithOptions() error = %v", err)
	}
	<-fake.startCh

	fake.sendSizedScreencastFrame(t, ctx, fakeScreencastSpec{
		seq: 1, imgSize: image.Pt(320, 240), metaSize: image.Pt(320, 240),
		fillColor: color.RGBA{R: 100, G: 0, B: 0, A: 255},
	})
	<-fake.ackCh
	<-frames

	// Wait until stale settle screenshot #1 is in flight.
	<-started

	// Send a newer page update while screenshot #1 is in flight, then release screenshot #1.
	fake.sendSizedScreencastFrame(t, ctx, fakeScreencastSpec{
		seq: 2, imgSize: image.Pt(320, 240), metaSize: image.Pt(320, 240),
		fillColor: color.RGBA{R: 0, G: 120, B: 0, A: 255},
	})
	<-fake.ackCh

	// Wait for newer motion frame to be published, then release stale screenshot #1.
	gotMotion := <-frames
	if len(gotMotion.PNG) != 0 {
		t.Fatalf("expected newer motion RGBA frame, got PNG")
	}
	close(releaseFirst)

	select {
	case settled := <-frames:
		if bytes.Equal(settled.PNG, stalePNG) {
			t.Fatal("stale PNG from earlier frame overwrote newer motion frame")
		}
		if !bytes.Equal(settled.PNG, freshPNG) {
			t.Fatalf("expected freshPNG after settle, got %d bytes", len(settled.PNG))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for fresh settle PNG")
	}
}

func TestScreencastIdleLosslessCancelsStaleScreenshotOnFocusSwitchAndResize(t *testing.T) {
	for _, trigger := range []string{"resize", "focus"} {
		t.Run(trigger, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			stalePNG := encodeSolidPNG(t, image.Pt(320, 240), color.RGBA{R: 255, G: 0, B: 0, A: 255})
			started := make(chan struct{}, 1)
			release := make(chan struct{})
			var shotNum atomic.Int32

			fake := newFakeCDPServer(t, color.RGBA{R: 10, G: 20, B: 30, A: 255})
			fake.extraPages = []map[string]any{
				{"targetId": "page-2", "type": "page", "url": "about:blank"},
			}
			fake.onScreenshot = func(shotCtx context.Context, _ string) []byte {
				if shotNum.Add(1) == 1 {
					started <- struct{}{}
					select {
					case <-release:
					case <-shotCtx.Done():
					}
					return stalePNG
				}
				return encodeSolidPNG(t, image.Pt(400, 300), color.RGBA{R: 0, G: 0, B: 255, A: 255})
			}

			client := chrome.NewClient(fake.srv.URL)
			t.Cleanup(func() { _ = client.Close() })
			if err := client.Connect(ctx); err != nil {
				t.Fatalf("Connect() error = %v", err)
			}
			frames, err := client.StartCaptureWithOptions(ctx, chrome.CaptureOptions{
				FirstFrameFallback: 2 * time.Second,
				IdleLossless:       true,
				IdleLosslessDelay:  50 * time.Millisecond,
			})
			if err != nil {
				t.Fatalf("StartCaptureWithOptions() error = %v", err)
			}
			<-fake.startCh

			fake.sendSizedScreencastFrame(t, ctx, fakeScreencastSpec{
				seq: 1, imgSize: image.Pt(320, 240), metaSize: image.Pt(320, 240),
				fillColor: color.RGBA{R: 80, G: 80, B: 80, A: 255},
			})
			<-fake.ackCh
			<-frames
			<-started

			if trigger == "resize" {
				if err := client.SetViewport(ctx, protocol.ResizeEvent{Width: 400, Height: 300, DeviceScaleFactor: 1}); err != nil {
					t.Fatalf("SetViewport() error = %v", err)
				}
			} else {
				if err := client.SelectPage(ctx, "page-2"); err != nil {
					t.Fatalf("SelectPage(page-2) error = %v", err)
				}
			}
			// Give focusAndFallbackLoop a moment to process the viewport/focus signal before unblocking stale shot.
			time.Sleep(30 * time.Millisecond)
			close(release)

			select {
			case frame := <-frames:
				if bytes.Equal(frame.PNG, stalePNG) {
					t.Fatalf("stale PNG leaked through after %s", trigger)
				}
			case <-time.After(150 * time.Millisecond):
			}
		})
	}
}

func TestScreencastAnchorRequestEmitsPNGDuringContinuousMotion(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	anchorPNG := encodeSolidPNG(t, image.Pt(320, 240), color.RGBA{R: 12, G: 180, B: 220, A: 255})
	fake := newFakeCDPServer(t, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	fake.screenshotPNG = anchorPNG

	client := chrome.NewClient(fake.srv.URL)
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}

	anchorReqs := make(chan struct{}, 1)
	frames, err := client.StartCaptureWithOptions(ctx, chrome.CaptureOptions{
		FirstFrameFallback: 2 * time.Second,
		IdleLossless:       true,
		IdleLosslessDelay:  5 * time.Second,
		MinFrameInterval:   -1,
		AnchorRequests:     anchorReqs,
	})
	if err != nil {
		t.Fatalf("StartCaptureWithOptions() error = %v", err)
	}
	<-fake.startCh

	fake.sendSizedScreencastFrame(t, ctx, fakeScreencastSpec{
		seq: 1, imgSize: image.Pt(320, 240), metaSize: image.Pt(320, 240),
		fillColor: color.RGBA{R: 50, G: 60, B: 70, A: 255},
	})
	<-fake.ackCh
	<-frames

	anchorReqs <- struct{}{}
	// Even if motion frames arrive while anchor is requested, the PNG anchor publishes for the same generation.
	fake.sendSizedScreencastFrame(t, ctx, fakeScreencastSpec{
		seq: 2, imgSize: image.Pt(320, 240), metaSize: image.Pt(320, 240),
		fillColor: color.RGBA{R: 60, G: 70, B: 80, A: 255},
	})
	<-fake.ackCh

	deadline := time.After(2 * time.Second)
	for {
		select {
		case f := <-frames:
			if bytes.Equal(f.PNG, anchorPNG) {
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for on-demand PNG anchor during continuous motion")
		}
	}
}

