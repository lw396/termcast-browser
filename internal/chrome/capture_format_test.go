package chrome_test

import (
	"bytes"
	"context"
	"encoding/base64"
	json "encoding/json/v2"
	"image"
	"image/color"
	"image/jpeg"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/protocol"
)

func encodeSolidJPEG(t *testing.T, size image.Point, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, size.X, size.Y))
	for y := range size.Y {
		for x := range size.X {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 92}); err != nil {
		t.Fatalf("jpeg.Encode() error = %v", err)
	}
	return buf.Bytes()
}

func (f *fakeCDPServer) sendEncodedScreencastFrame(t *testing.T, ctx context.Context, sessionID string, seq int64, raw []byte) {
	t.Helper()
	evt := fakeCDPMessage{
		Method:    "Page.screencastFrame",
		SessionID: sessionID,
		Params: map[string]any{
			"data":      base64.StdEncoding.EncodeToString(raw),
			"sessionId": seq,
			"metadata": map[string]any{
				"deviceWidth":  16,
				"deviceHeight": 16,
				"timestamp":    float64(seq),
			},
		},
	}
	payload, err := json.Marshal(evt)
	if err != nil {
		t.Fatalf("marshal event error = %v", err)
	}
	f.mu.Lock()
	conn := f.conn
	err = conn.Write(ctx, websocket.MessageText, payload)
	f.mu.Unlock()
	if err != nil {
		t.Fatalf("write screencast event error = %v", err)
	}
}

func waitScreencastStartParams(t *testing.T, ch <-chan map[string]any) map[string]any {
	t.Helper()
	select {
	case params := <-ch:
		return params
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Page.startScreencast params")
		return nil
	}
}

func TestScreencastDynamicFormatSwitchAndSourceFormatTagging(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	fake := newFakeCDPServer(t, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	client := chrome.NewClient(fake.srv.URL)
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}

	formatCh := make(chan chrome.ScreencastFormat, 4)
	frames, err := client.StartCaptureWithOptions(ctx, chrome.CaptureOptions{
		FirstFrameFallback: 2 * time.Second,
		MinFrameInterval:   -1,
		Format:             chrome.ScreencastFormatJPEG,
		FormatChanges:      formatCh,
	})
	if err != nil {
		t.Fatalf("StartCaptureWithOptions() error = %v", err)
	}

	initial := waitScreencastStartParams(t, fake.startParams)
	if got, _ := initial["format"].(string); got != "jpeg" {
		t.Fatalf("initial format = %q, want jpeg", got)
	}
	if _, ok := initial["quality"]; !ok {
		t.Fatalf("initial jpeg startScreencast missing quality: %+v", initial)
	}

	// Send JPEG frame -> SourceFormat tagged jpeg.
	jpegBytes := encodeSolidJPEG(t, image.Pt(16, 16), color.RGBA{R: 200, G: 40, B: 60, A: 255})
	fake.sendEncodedScreencastFrame(t, ctx, "session-1", 1, jpegBytes)
	select {
	case frame := <-frames:
		if frame.SourceFormat != chrome.ScreencastFormatJPEG {
			t.Fatalf("jpeg frame SourceFormat = %q, want jpeg", frame.SourceFormat)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for jpeg frame")
	}

	// Switch to PNG -> Page.startScreencast restarts with format=png and no quality field.
	formatCh <- chrome.ScreencastFormatPNG
	toPNG := waitScreencastStartParams(t, fake.startParams)
	if got, _ := toPNG["format"].(string); got != "png" {
		t.Fatalf("switched format = %q, want png", got)
	}
	if _, hasQuality := toPNG["quality"]; hasQuality {
		t.Fatalf("png startScreencast unexpectedly set quality: %+v", toPNG)
	}

	// Duplicate PNG request is a no-op (no redundant CDP call).
	formatCh <- chrome.ScreencastFormatPNG
	select {
	case extra := <-fake.startParams:
		t.Fatalf("unexpected redundant startScreencast for same format: %+v", extra)
	case <-time.After(60 * time.Millisecond):
	}

	// Send PNG frame -> SourceFormat tagged png.
	pngBytes := encodeSolidPNG(t, image.Pt(16, 16), color.RGBA{R: 32, G: 96, B: 255, A: 255})
	fake.sendEncodedScreencastFrame(t, ctx, "session-1", 2, pngBytes)
	select {
	case frame := <-frames:
		if frame.SourceFormat != chrome.ScreencastFormatPNG {
			t.Fatalf("png frame SourceFormat = %q, want png", frame.SourceFormat)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for png frame")
	}

	// Revert to JPEG -> Page.startScreencast restarts with format=jpeg and quality=92.
	formatCh <- chrome.ScreencastFormatJPEG
	toJPEG := waitScreencastStartParams(t, fake.startParams)
	if got, _ := toJPEG["format"].(string); got != "jpeg" {
		t.Fatalf("reverted format = %q, want jpeg", got)
	}
	if _, hasQuality := toJPEG["quality"]; !hasQuality {
		t.Fatalf("reverted jpeg startScreencast missing quality: %+v", toJPEG)
	}
}

func TestScreencastFormatResetsOnViewportResizeAndTabSwitchWithoutStaleFrames(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	fake := newFakeCDPServer(t, color.RGBA{R: 20, G: 20, B: 20, A: 255})
	fake.extraPages = []map[string]any{
		{"targetId": "page-2", "type": "page", "url": "about:blank"},
	}
	client := chrome.NewClient(fake.srv.URL)
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}

	formatCh := make(chan chrome.ScreencastFormat, 4)
	resets := make(chan chrome.ScreencastFormat, 4)
	frames, err := client.StartCaptureWithOptions(ctx, chrome.CaptureOptions{
		FirstFrameFallback: 2 * time.Second,
		MinFrameInterval:   -1,
		Format:             chrome.ScreencastFormatJPEG,
		FormatChanges:      formatCh,
		OnFormatReset: func(f chrome.ScreencastFormat) {
			resets <- f
		},
	})
	if err != nil {
		t.Fatalf("StartCaptureWithOptions() error = %v", err)
	}
	_ = waitScreencastStartParams(t, fake.startParams)

	// Switch to PNG first.
	formatCh <- chrome.ScreencastFormatPNG
	if got, _ := waitScreencastStartParams(t, fake.startParams)["format"].(string); got != "png" {
		t.Fatalf("switched format = %q, want png", got)
	}

	// Viewport resize resets screencast back to JPEG and notifies OnFormatReset.
	if err := client.SetViewport(ctx, protocol.Viewport{Width: 16, Height: 16, DeviceScaleFactor: 1}); err != nil {
		t.Fatalf("SetViewport() error = %v", err)
	}
	if got, _ := waitScreencastStartParams(t, fake.startParams)["format"].(string); got != "jpeg" {
		t.Fatalf("post-resize format = %q, want jpeg", got)
	}
	select {
	case resetFmt := <-resets:
		if resetFmt != chrome.ScreencastFormatJPEG {
			t.Fatalf("resize OnFormatReset = %q, want jpeg", resetFmt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnFormatReset on viewport resize")
	}

	// Switch back to PNG, then switch tab -> resets to JPEG and drops stale session-1 frames.
	formatCh <- chrome.ScreencastFormatPNG
	if got, _ := waitScreencastStartParams(t, fake.startParams)["format"].(string); got != "png" {
		t.Fatalf("re-switched format = %q, want png", got)
	}

	if err := client.SelectPage(ctx, "page-2"); err != nil {
		t.Fatalf("SelectPage(page-2) error = %v", err)
	}
	if got, _ := waitScreencastStartParams(t, fake.startParams)["format"].(string); got != "jpeg" {
		t.Fatalf("post-tab-switch format = %q, want jpeg", got)
	}
	select {
	case resetFmt := <-resets:
		if resetFmt != chrome.ScreencastFormatJPEG {
			t.Fatalf("tab-switch OnFormatReset = %q, want jpeg", resetFmt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnFormatReset on tab switch")
	}

	// Stale frame from old tab session-1 must be ignored; new tab session-page-2 frame arrives.
	fake.sendEncodedScreencastFrame(t, ctx, "session-1", 10, encodeSolidPNG(t, image.Pt(16, 16), color.RGBA{R: 255, G: 0, B: 0, A: 255}))
	fake.sendEncodedScreencastFrame(t, ctx, "session-page-2", 11, encodeSolidJPEG(t, image.Pt(16, 16), color.RGBA{R: 0, G: 220, B: 40, A: 255}))

	select {
	case frame := <-frames:
		got := sampleCenterColor(frame)
		if got.G < 180 || got.R > 40 {
			t.Fatalf("received stale frame RGB=(%d,%d,%d), want green page-2 frame", got.R, got.G, got.B)
		}
		if frame.SourceFormat != chrome.ScreencastFormatJPEG {
			t.Fatalf("post-tab-switch frame SourceFormat = %q, want jpeg", frame.SourceFormat)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for page-2 frame")
	}

	// Closing FormatChanges must not cause errors or busy loops.
	close(formatCh)
	fake.sendEncodedScreencastFrame(t, ctx, "session-page-2", 12, encodeSolidJPEG(t, image.Pt(16, 16), color.RGBA{R: 10, G: 80, B: 210, A: 255}))
	select {
	case frame := <-frames:
		if got := sampleCenterColor(frame); got.B < 170 {
			t.Fatalf("post-close frame RGB=(%d,%d,%d), want blue", got.R, got.G, got.B)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for frame after closing FormatChanges")
	}
}
