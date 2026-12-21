package chrome_test

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"sync"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/protocol"
)

func TestSetCapturePacingAdjustsAckIntervalAndSuppressesBoostWithoutRestartingScreencast(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	fake := newFakeCDPServer(t, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	client := chrome.NewClient(fake.srv.URL)
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}
	if err := client.SetViewport(ctx, protocol.ResizeEvent{Width: 40, Height: 24, DeviceScaleFactor: 2}); err != nil {
		t.Fatalf("SetViewport() error = %v", err)
	}
	if _, err := client.StartCaptureWithOptions(ctx, chrome.CaptureOptions{
		FirstFrameFallback: 2 * time.Second,
		MinFrameInterval:   33 * time.Millisecond,
	}); err != nil {
		t.Fatalf("StartCaptureWithOptions() error = %v", err)
	}
	<-fake.startParams

	// Slow down capture pacing to ~15fps (80ms for deterministic race-mode margin) with boost suppressed.
	client.SetCapturePacing(chrome.CapturePacing{
		MinFrameInterval:   80 * time.Millisecond,
		AllowInteractBoost: false,
		MotionScale:        1.0,
	})
	if err := client.DispatchMouse(ctx, protocol.MouseEvent{
		Action: protocol.MouseMove,
		X:      10,
		Y:      10,
	}); err != nil {
		t.Fatalf("DispatchMouse() error = %v", err)
	}

	fake.sendSizedScreencastFrame(t, ctx, fakeScreencastSpec{
		seq:       1,
		imgSize:   image.Pt(80, 48),
		metaSize:  image.Pt(40, 24),
		fillColor: color.RGBA{R: 200, G: 40, B: 40, A: 255},
	})
	<-fake.ackCh
	t0 := time.Now()

	fake.sendSizedScreencastFrame(t, ctx, fakeScreencastSpec{
		seq:       2,
		imgSize:   image.Pt(80, 48),
		metaSize:  image.Pt(40, 24),
		fillColor: color.RGBA{R: 40, G: 200, B: 40, A: 255},
	})
	<-fake.ackCh
	if congestedGap := time.Since(t0); congestedGap < 65*time.Millisecond {
		t.Fatalf("congested ack gap = %v, want >= 65ms (boost suppressed)", congestedGap)
	}

	// Restore healthy pacing with interaction boost enabled.
	client.SetCapturePacing(chrome.CapturePacing{
		MinFrameInterval:   33 * time.Millisecond,
		AllowInteractBoost: true,
		MotionScale:        1.0,
	})
	if err := client.DispatchMouse(ctx, protocol.MouseEvent{
		Action: protocol.MouseMove,
		X:      20,
		Y:      20,
	}); err != nil {
		t.Fatalf("DispatchMouse(healthy) error = %v", err)
	}

	time.Sleep(45 * time.Millisecond)
	fake.sendSizedScreencastFrame(t, ctx, fakeScreencastSpec{
		seq:       3,
		imgSize:   image.Pt(80, 48),
		metaSize:  image.Pt(40, 24),
		fillColor: color.RGBA{R: 40, G: 40, B: 200, A: 255},
	})
	<-fake.ackCh
	t1 := time.Now()

	fake.sendSizedScreencastFrame(t, ctx, fakeScreencastSpec{
		seq:       4,
		imgSize:   image.Pt(80, 48),
		metaSize:  image.Pt(40, 24),
		fillColor: color.RGBA{R: 200, G: 200, B: 40, A: 255},
	})
	<-fake.ackCh
	if boostedGap := time.Since(t1); boostedGap >= 55*time.Millisecond {
		t.Fatalf("healthy boosted ack gap = %v, want < 55ms", boostedGap)
	}

	select {
	case extra := <-fake.startParams:
		t.Fatalf("pacing-only update unexpectedly restarted Page.startScreencast: %+v", extra)
	case <-time.After(60 * time.Millisecond):
	}
}

func TestSetCapturePacingScalesScreencastBoundsAcceptsScaledFramesAndRestoresIdlePNG(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	nativePNG := encodeSolidPNG(t, image.Pt(160, 100), color.RGBA{R: 20, G: 190, B: 90, A: 255})
	fake := newFakeCDPServer(t, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	fake.screenshotPNG = nativePNG

	var (
		mu             sync.Mutex
		emulationCalls int
		trackEmulation bool
	)
	fake.onCommand = func(req fakeCDPMessage) {
		mu.Lock()
		if trackEmulation && req.Method == "Emulation.setDeviceMetricsOverride" {
			emulationCalls++
		}
		mu.Unlock()
	}

	client := chrome.NewClient(fake.srv.URL)
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}
	if err := client.SetViewport(ctx, protocol.ResizeEvent{Width: 80, Height: 50, DeviceScaleFactor: 2}); err != nil {
		t.Fatalf("SetViewport() error = %v", err)
	}

	mu.Lock()
	trackEmulation = true
	mu.Unlock()

	frames, err := client.StartCaptureWithOptions(ctx, chrome.CaptureOptions{
		FirstFrameFallback: 2 * time.Second,
		IdleLossless:       true,
		IdleLosslessDelay:  70 * time.Millisecond,
		MinFrameInterval:   10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("StartCaptureWithOptions() error = %v", err)
	}

	initial := waitStartParams(t, fake.startParams)
	assertScreencastMaxBounds(t, initial, 160, 100)

	// Sustained severe congestion step 1: 0.75 scale -> 120x75 physical bounds.
	client.SetCapturePacing(chrome.CapturePacing{
		MinFrameInterval:   67 * time.Millisecond,
		AllowInteractBoost: false,
		MotionScale:        0.75,
	})
	step1 := waitStartParams(t, fake.startParams)
	assertScreencastMaxBounds(t, step1, 120, 75)

	// Stale frame with mismatched CSS metadata must still be dropped.
	fake.sendSizedScreencastFrame(t, ctx, fakeScreencastSpec{
		seq:       1,
		imgSize:   image.Pt(120, 75),
		metaSize:  image.Pt(40, 25),
		fillColor: color.RGBA{R: 220, G: 10, B: 10, A: 255},
	})
	<-fake.ackCh

	// Valid scaled motion frame (120x75, CSS meta 80x50) must be accepted.
	fake.sendSizedScreencastFrame(t, ctx, fakeScreencastSpec{
		seq:       2,
		imgSize:   image.Pt(120, 75),
		metaSize:  image.Pt(80, 50),
		fillColor: color.RGBA{R: 30, G: 90, B: 220, A: 255},
	})
	<-fake.ackCh

	motion := waitCaptureFrame(t, frames)
	if motion.Width != 120 || motion.Height != 75 || len(motion.PNG) != 0 {
		t.Fatalf("scaled motion frame = %dx%d png=%d, want 120x75 RGBA", motion.Width, motion.Height, len(motion.PNG))
	}

	// When motion pauses, idle lossless PNG refinement restores full native 160x100 PNG.
	settled := waitCaptureFrame(t, frames)
	if settled.Width != 160 || settled.Height != 100 || !bytes.Equal(settled.PNG, nativePNG) {
		t.Fatalf("settled frame = %dx%d pngLen=%d, want native 160x100 PNG (%d bytes)",
			settled.Width, settled.Height, len(settled.PNG), len(nativePNG))
	}

	// Step 2: 0.50 scale -> 80x50 physical bounds, then restore to 1.0 -> 160x100.
	client.SetCapturePacing(chrome.CapturePacing{
		MinFrameInterval:   67 * time.Millisecond,
		AllowInteractBoost: false,
		MotionScale:        0.5,
	})
	step2 := waitStartParams(t, fake.startParams)
	assertScreencastMaxBounds(t, step2, 80, 50)

	client.SetCapturePacing(chrome.CapturePacing{
		MinFrameInterval:   33 * time.Millisecond,
		AllowInteractBoost: true,
		MotionScale:        1.0,
	})
	restored := waitStartParams(t, fake.startParams)
	assertScreencastMaxBounds(t, restored, 160, 100)

	mu.Lock()
	gotEmulation := emulationCalls
	mu.Unlock()
	if gotEmulation != 0 {
		t.Fatalf("Emulation.setDeviceMetricsOverride called %d times during motion scaling, want 0", gotEmulation)
	}
}

func TestSetCapturePacingPreservesAgentSpaceViewportAndScreencastIsolation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	fake := newFakeCDPServer(t, color.RGBA{R: 10, G: 20, B: 30, A: 255})

	var (
		mu             sync.Mutex
		agentEmulation int
		agentStarts    []map[string]any
	)
	fake.onCommand = func(req fakeCDPMessage) {
		mu.Lock()
		defer mu.Unlock()
		if req.SessionID != "session-agent-1" {
			return
		}
		if req.Method == "Emulation.setDeviceMetricsOverride" {
			agentEmulation++
		}
		if req.Method == "Page.startScreencast" {
			agentStarts = append(agentStarts, req.Params)
		}
	}

	proxy := chrome.NewProxy(chrome.ProxyConfig{})
	client := chrome.NewClientWithConfig(chrome.ClientConfig{
		CDPAddr: fake.srv.URL,
		Proxy:   proxy,
	})
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}
	if err := client.SetViewport(ctx, protocol.ResizeEvent{Width: 400, Height: 300, DeviceScaleFactor: 2}); err != nil {
		t.Fatalf("SetViewport(user) error = %v", err)
	}

	stateCh, unsub := client.WatchState()
	defer unsub()
	proxy.RegisterAgentPage("worker", protocol.PageSummary{
		PageID: "agent-1",
		Title:  "Agent",
		URL:    "https://agent.test",
	})
	waitForWorkspaceState(t, stateWaiter{client: client, ch: stateCh}, func(s protocol.WorkspaceState) bool {
		return len(s.Pages) == 2
	})
	if err := client.SelectPage(ctx, "agent-1"); err != nil {
		t.Fatalf("SelectPage(agent-1) error = %v", err)
	}
	if focused, ok := client.FocusedPage(); !ok || focused.Kind != protocol.WorkspaceAgent {
		t.Fatalf("FocusedPage() = (%+v, %v), want WorkspaceAgent", focused, ok)
	}

	if _, err := client.StartCaptureWithOptions(ctx, chrome.CaptureOptions{
		FirstFrameFallback: 2 * time.Second,
	}); err != nil {
		t.Fatalf("StartCaptureWithOptions() error = %v", err)
	}
	initial := waitStartParams(t, fake.startParams)
	if _, hasW := initial["maxWidth"]; hasW {
		t.Fatalf("Agent Space initial startScreencast set maxWidth: %+v", initial)
	}

	// Trigger severe congestion motion scaling while focused on Agent Space.
	client.SetCapturePacing(chrome.CapturePacing{
		MinFrameInterval:   67 * time.Millisecond,
		AllowInteractBoost: false,
		MotionScale:        0.5,
	})

	select {
	case extra := <-fake.startParams:
		t.Fatalf("motion scaling unexpectedly restarted Agent Space screencast: %+v", extra)
	case <-time.After(100 * time.Millisecond):
	}

	mu.Lock()
	gotEmul := agentEmulation
	gotStarts := len(agentStarts)
	mu.Unlock()
	if gotEmul != 0 {
		t.Fatalf("Agent Space Emulation.setDeviceMetricsOverride count = %d, want 0", gotEmul)
	}
	if gotStarts != 1 {
		t.Fatalf("Agent Space Page.startScreencast count = %d, want 1", gotStarts)
	}
}

func waitStartParams(t *testing.T, ch <-chan map[string]any) map[string]any {
	t.Helper()
	select {
	case params := <-ch:
		return params
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Page.startScreencast params")
		return nil
	}
}

func waitCaptureFrame(t *testing.T, ch <-chan chrome.CapturedFrame) chrome.CapturedFrame {
	t.Helper()
	select {
	case f := <-ch:
		return f
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for captured frame")
		return chrome.CapturedFrame{}
	}
}

func assertScreencastMaxBounds(t *testing.T, params map[string]any, wantW, wantH int) {
	t.Helper()
	if gotW, gotH := params["maxWidth"], params["maxHeight"]; gotW != float64(wantW) || gotH != float64(wantH) {
		t.Fatalf("Page.startScreencast max=(%v,%v), want (%d,%d)", gotW, gotH, wantW, wantH)
	}
}
