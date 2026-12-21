package chrome_test

import (
	"context"
	"image"
	"image/color"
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
