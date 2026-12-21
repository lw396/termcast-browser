package chrome_test

import (
	"context"
	"image"
	"image/color"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/protocol"
)

func TestScreencastAcceptsHiDPIPhysicalFramesAndRejectsStale(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	fake := newFakeCDPServer(t, color.RGBA{R: 10, G: 20, B: 30, A: 255})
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
	})
	if err != nil {
		t.Fatalf("StartCaptureWithOptions() error = %v", err)
	}
	<-fake.startCh

	// Stale pre-resize frame must be dropped.
	fake.sendSizedScreencastFrame(t, ctx, fakeScreencastSpec{
		seq:       1,
		imgSize:   image.Pt(600, 320),
		metaSize:  image.Pt(300, 160),
		fillColor: color.RGBA{R: 220, G: 20, B: 20, A: 255},
	})
	<-fake.ackCh

	select {
	case stale := <-frames:
		t.Fatalf("stale pre-resize frame %dx%d was published, want dropped", stale.Width, stale.Height)
	case <-time.After(80 * time.Millisecond):
	}

	// Valid HiDPI frame: CSS metadata 400x220, physical pixels 800x440.
	fake.sendSizedScreencastFrame(t, ctx, fakeScreencastSpec{
		seq:       2,
		imgSize:   image.Pt(800, 440),
		metaSize:  image.Pt(400, 220),
		fillColor: color.RGBA{R: 20, G: 210, B: 60, A: 255},
	})
	<-fake.ackCh

	select {
	case frame := <-frames:
		if frame.Width != 800 || frame.Height != 440 {
			t.Fatalf("published HiDPI frame = %dx%d, want 800x440", frame.Width, frame.Height)
		}
		got := sampleCenterColor(frame)
		if got.R != 20 || got.G != 210 || got.B != 60 {
			t.Fatalf("published HiDPI frame color = (%d,%d,%d), want green (20,210,60)", got.R, got.G, got.B)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for HiDPI screencast frame (likely falsely dropped as stale)")
	}
}

func TestClientZoomAppliesReflowToUserSpaceAndPreservesAgentSpace(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	var mu sync.Mutex
	var recorded []recordedCDPCommand
	srv := startFakeAgentLayoutCDPServer(t, func(cmd recordedCDPCommand) {
		mu.Lock()
		recorded = append(recorded, cmd)
		mu.Unlock()
	})
	defer srv.Close()

	proxy := chrome.NewProxy(chrome.ProxyConfig{})
	proxy.RegisterAgentPage("agent", protocol.PageSummary{
		PageID: "agent-1",
		Title:  "Agent Task",
		URL:    "https://agent.test",
	})
	client := chrome.NewClientWithConfig(chrome.ClientConfig{
		CDPAddr: "ws" + strings.TrimPrefix(srv.URL, "http"),
		Proxy:   proxy,
	})
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}

	if err := client.SetViewport(ctx, protocol.ResizeEvent{Width: 400, Height: 220, DeviceScaleFactor: 2}); err != nil {
		t.Fatalf("SetViewport() error = %v", err)
	}
	if err := client.Zoom(ctx, protocol.ZoomIn); err != nil {
		t.Fatalf("Zoom(in) error = %v", err)
	}
	focused, ok := client.FocusedPage()
	if !ok || focused.Width >= 400 || focused.Zoom <= 1.0 {
		t.Fatalf("FocusedPage after ZoomIn = %+v (ok=%v), want width < 400 and zoom > 1.0", focused, ok)
	}

	if err := client.SelectPage(ctx, "agent-1"); err != nil {
		t.Fatalf("SelectPage(agent-1) error = %v", err)
	}
	if err := client.Zoom(ctx, protocol.ZoomIn); err != nil {
		t.Fatalf("Zoom(in on agent) error = %v", err)
	}
	agentPage, ok := client.FocusedPage()
	if !ok || agentPage.Width != 1200 || agentPage.Height != 600 || agentPage.Zoom != 0 {
		t.Fatalf("Agent FocusedPage after ZoomIn = %+v (ok=%v), want untouched 1200x600 zoom=0", agentPage, ok)
	}

	if err := client.SelectPage(ctx, "user-1"); err != nil {
		t.Fatalf("SelectPage(user-1) error = %v", err)
	}
	if err := client.Zoom(ctx, protocol.ZoomReset); err != nil {
		t.Fatalf("Zoom(reset) error = %v", err)
	}
	resetPage, _ := client.FocusedPage()
	if resetPage.Width != 400 || resetPage.Height != 220 || resetPage.Zoom != 1.0 {
		t.Fatalf("User FocusedPage after ZoomReset = %+v, want 400x220 zoom=1.0", resetPage)
	}

	mu.Lock()
	cmds := append([]recordedCDPCommand(nil), recorded...)
	mu.Unlock()
	for _, cmd := range cmds {
		if cmd.Method == "Emulation.setDeviceMetricsOverride" && cmd.SessionID == "sess-agent-1" {
			t.Fatalf("forbidden Emulation.setDeviceMetricsOverride sent to Agent Space: %+v", cmd)
		}
	}
}

func TestClientHiDPIAndZoomRealChromium(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome HiDPI/zoom integration test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	page := newHiDPIDOMPage(t)
	client := startRealChromiumClient(t, ctx, page.url)

	if err := client.SetViewport(ctx, protocol.ResizeEvent{Width: 400, Height: 220, DeviceScaleFactor: 2}); err != nil {
		t.Fatalf("SetViewport(dpr=2) error = %v", err)
	}
	page.waitFor(t, 5*time.Second, func(s hidpiDOMState) bool {
		return s.innerWidth == 400 && s.innerHeight == 220 && s.dpr == 2
	})

	shot, err := client.CaptureScreenshot(ctx)
	if err != nil {
		t.Fatalf("CaptureScreenshot(dpr=2) error = %v", err)
	}
	if shot.Width != 800 || shot.Height != 440 {
		t.Fatalf("CaptureScreenshot(dpr=2) = %dx%d, want physical 800x440", shot.Width, shot.Height)
	}

	// Long fallback delay ensures frames come from Page.startScreencast, not screenshot fallback.
	frames, err := client.StartCaptureWithOptions(ctx, chrome.CaptureOptions{
		FirstFrameFallback: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartCaptureWithOptions() error = %v", err)
	}
	waitForHiDPIFrame(t, frames, image.Pt(400, 220), image.Pt(800, 440))

	// Zoom in: CSS innerWidth must shrink (reflow) and DPR must increase.
	if err := client.Zoom(ctx, protocol.ZoomIn); err != nil {
		t.Fatalf("Zoom(in) error = %v", err)
	}
	page.waitFor(t, 5*time.Second, func(s hidpiDOMState) bool {
		return s.innerWidth < 400 && s.dpr > 2
	})

	// Zoom reset: returns to 400x220 @ dpr=2 and screencast continues delivering frames.
	if err := client.Zoom(ctx, protocol.ZoomReset); err != nil {
		t.Fatalf("Zoom(reset) error = %v", err)
	}
	page.waitFor(t, 5*time.Second, func(s hidpiDOMState) bool {
		return s.innerWidth == 400 && s.innerHeight == 220 && s.dpr == 2
	})
	waitForHiDPIFrame(t, frames, image.Pt(400, 220), image.Pt(800, 440))
}

func waitForHiDPIFrame(t *testing.T, frames <-chan chrome.CapturedFrame, wants ...image.Point) {
	t.Helper()
	deadline := time.After(6 * time.Second)
	var last image.Point
	for {
		select {
		case f, ok := <-frames:
			if !ok {
				t.Fatalf("frames channel closed before matching %v (last=%v)", wants, last)
			}
			last = image.Pt(f.Width, f.Height)
			for _, w := range wants {
				if f.Width == w.X && f.Height == w.Y {
					return
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for HiDPI frame in %v (last=%v)", wants, last)
		}
	}
}

type hidpiDOMState struct {
	innerWidth  int
	innerHeight int
	dpr         float64
}

type hidpiDOMPage struct {
	url string
	mu  sync.Mutex
	cur hidpiDOMState
}

func newHiDPIDOMPage(t *testing.T) *hidpiDOMPage {
	t.Helper()
	p := &hidpiDOMPage{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/report" {
			q := r.URL.Query()
			p.mu.Lock()
			p.cur.innerWidth, _ = strconv.Atoi(q.Get("w"))
			p.cur.innerHeight, _ = strconv.Atoi(q.Get("h"))
			p.cur.dpr, _ = strconv.ParseFloat(q.Get("dpr"), 64)
			p.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!doctype html><html><body style="margin:0;background:#1070d0;">
<div id="tick" style="width:20px;height:20px;background:#ffffff;"></div>
<script>
let n = 0;
function report() {
  fetch('/report?w=' + window.innerWidth + '&h=' + window.innerHeight + '&dpr=' + window.devicePixelRatio);
}
window.addEventListener('resize', report);
window.addEventListener('load', report);
setInterval(() => {
  n++;
  document.getElementById('tick').style.opacity = (n % 2 === 0) ? '1' : '0.5';
  report();
}, 100);
</script></body></html>`))
	}))
	t.Cleanup(srv.Close)
	p.url = srv.URL
	return p
}

func (p *hidpiDOMPage) waitFor(t *testing.T, timeout time.Duration, pred func(hidpiDOMState) bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		snap := p.cur
		p.mu.Unlock()
		if pred(snap) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	p.mu.Lock()
	snap := p.cur
	p.mu.Unlock()
	t.Fatalf("timed out waiting for HiDPI DOM state, last = %+v", snap)
}
