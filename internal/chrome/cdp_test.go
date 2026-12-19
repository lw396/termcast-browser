package chrome_test

import (
	"context"
	"image/color"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
)

func TestClientConnectAndNavigateRealChromium(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome CDP test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!doctype html><html><body style="margin:0;background:#10c020;"></body></html>`))
	}))
	defer srv.Close()

	proc := chrome.NewProcess(chrome.ProcessConfig{
		UserDataDir:   filepath.Join(t.TempDir(), "profile"),
		InitialWidth:  320,
		InitialHeight: 240,
	})
	t.Cleanup(func() { _ = proc.Close() })
	if err := proc.Start(ctx); err != nil {
		t.Fatalf("proc.Start() error = %v", err)
	}

	client := chrome.NewClient(proc.CDPAddr())
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("client.Connect() error = %v", err)
	}
	if client.FocusedPageID() == "" {
		t.Fatal("FocusedPageID() is empty after Connect()")
	}

	if err := client.Navigate(ctx, srv.URL); err != nil {
		t.Fatalf("client.Navigate() error = %v", err)
	}

	frame := waitForColorFrame(t, ctx, func() (chrome.CapturedFrame, error) {
		return client.CaptureScreenshot(ctx)
	}, func(c color.RGBA) bool {
		return c.R < 60 && c.G > 150 && c.B < 80
	})
	if frame.Format != "rgba" || frame.Width <= 0 || frame.Height <= 0 {
		t.Fatalf("unexpected frame metadata: %dx%d format=%q", frame.Width, frame.Height, frame.Format)
	}
	if len(frame.Data) != frame.Width*frame.Height*4 {
		t.Fatalf("frame len = %d, want %d", len(frame.Data), frame.Width*frame.Height*4)
	}
}

func waitForColorFrame(
	t *testing.T,
	ctx context.Context,
	capture func() (chrome.CapturedFrame, error),
	match func(color.RGBA) bool,
) chrome.CapturedFrame {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var last chrome.CapturedFrame
	var lastErr error
	for time.Now().Before(deadline) {
		frame, err := capture()
		if err == nil {
			last, lastErr = frame, nil
			if match(sampleCenterColor(frame)) {
				return frame
			}
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			t.Fatalf("context canceled waiting for page color: %v (last err: %v)", ctx.Err(), lastErr)
		case <-time.After(50 * time.Millisecond):
		}
	}
	if lastErr != nil {
		t.Fatalf("capture failed before matching color: %v", lastErr)
	}
	got := sampleCenterColor(last)
	t.Fatalf("center pixel (%d,%d,%d) did not match expected color", got.R, got.G, got.B)
	return last
}

func sampleCenterColor(frame chrome.CapturedFrame) color.RGBA {
	if frame.Width == 0 || frame.Height == 0 || len(frame.Data) < frame.Width*frame.Height*4 {
		return color.RGBA{}
	}
	idx := ((frame.Height/2)*frame.Width + (frame.Width / 2)) * 4
	return color.RGBA{
		R: frame.Data[idx],
		G: frame.Data[idx+1],
		B: frame.Data[idx+2],
		A: frame.Data[idx+3],
	}
}
