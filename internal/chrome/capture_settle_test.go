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
