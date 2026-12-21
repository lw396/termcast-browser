package chrome_test

import (
	"bytes"
	"context"
	"encoding/base64"
	json "encoding/json/v2"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/protocol"
)

type fakeCDPMessage struct {
	ID        int64          `json:"id,omitzero"`
	Method    string         `json:"method,omitempty"`
	SessionID string         `json:"sessionId,omitempty"`
	Params    map[string]any `json:"params,omitempty"`
	Result    map[string]any `json:"result,omitempty"`
}

type fakeCDPServer struct {
	srv           *httptest.Server
	mu            sync.Mutex
	conn          *websocket.Conn
	ackCh         chan int64
	startCh       chan struct{}
	startParams   chan map[string]any
	screenshotPNG []byte
	extraPages    []map[string]any
	onScreenshot  func(ctx context.Context, sessionID string) []byte
	onCommand     func(fakeCDPMessage)
}

func newFakeCDPServer(t *testing.T, screenshotColor color.RGBA) *fakeCDPServer {
	t.Helper()
	f := &fakeCDPServer{
		ackCh:         make(chan int64, 32),
		startCh:       make(chan struct{}, 1),
		startParams:   make(chan map[string]any, 4),
		screenshotPNG: encodeSolidPNG(t, image.Pt(16, 16), screenshotColor),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/json/version", func(w http.ResponseWriter, r *http.Request) {
		wsURL := "ws://" + r.Host + "/devtools/browser/fake"
		_, _ = w.Write([]byte(`{"webSocketDebuggerUrl":"` + wsURL + `"}`))
	})
	mux.HandleFunc("/devtools/browser/fake", f.handleWS)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeCDPServer) handleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	f.mu.Lock()
	f.conn = conn
	f.mu.Unlock()

	for {
		_, data, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		var req fakeCDPMessage
		if err := json.Unmarshal(data, &req); err != nil {
			continue
		}
		f.respond(r.Context(), conn, req)
	}
}

func (f *fakeCDPServer) respond(ctx context.Context, conn *websocket.Conn, req fakeCDPMessage) {
	f.mu.Lock()
	onCmd := f.onCommand
	f.mu.Unlock()
	if onCmd != nil {
		onCmd(req)
	}
	var result map[string]any
	switch req.Method {
	case "Target.getTargets":
		infos := []map[string]any{
			{"targetId": "page-1", "type": "page", "url": "about:blank"},
		}
		f.mu.Lock()
		infos = append(infos, f.extraPages...)
		f.mu.Unlock()
		result = map[string]any{"targetInfos": infos}
	case "Target.attachToTarget":
		tid, _ := req.Params["targetId"].(string)
		sid := "session-1"
		if tid != "" && tid != "page-1" {
			sid = "session-" + tid
		}
		result = map[string]any{"sessionId": sid}
	case "Page.startScreencast":
		result = map[string]any{}
		select {
		case f.startCh <- struct{}{}:
		default:
		}
		select {
		case f.startParams <- req.Params:
		default:
		}
	case "Page.screencastFrameAck":
		if sid, ok := req.Params["sessionId"].(float64); ok {
			f.ackCh <- int64(sid)
		}
		result = map[string]any{}
	case "Page.captureScreenshot":
		f.mu.Lock()
		hook := f.onScreenshot
		fallbackPNG := f.screenshotPNG
		f.mu.Unlock()
		if hook != nil {
			go func(id int64, sid string) {
				pngBytes := hook(ctx, sid)
				resp, _ := json.Marshal(fakeCDPMessage{
					ID:     id,
					Result: map[string]any{"data": base64.StdEncoding.EncodeToString(pngBytes)},
				})
				f.mu.Lock()
				_ = conn.Write(ctx, websocket.MessageText, resp)
				f.mu.Unlock()
			}(req.ID, req.SessionID)
			return
		}
		result = map[string]any{
			"data": base64.StdEncoding.EncodeToString(fallbackPNG),
		}
	default:
		result = map[string]any{}
	}

	resp, _ := json.Marshal(fakeCDPMessage{ID: req.ID, Result: result})
	f.mu.Lock()
	_ = conn.Write(ctx, websocket.MessageText, resp)
	f.mu.Unlock()
}

func (f *fakeCDPServer) sendScreencastFrame(t *testing.T, ctx context.Context, seq int64, c color.RGBA) {
	t.Helper()
	f.sendSizedScreencastFrame(t, ctx, fakeScreencastSpec{
		seq:       seq,
		imgSize:   image.Pt(16, 16),
		metaSize:  image.Pt(16, 16),
		fillColor: c,
	})
}

type fakeScreencastSpec struct {
	seq       int64
	imgSize   image.Point
	metaSize  image.Point
	fillColor color.RGBA
}

func (f *fakeCDPServer) sendSizedScreencastFrame(t *testing.T, ctx context.Context, spec fakeScreencastSpec) {
	t.Helper()
	pngData := encodeSolidPNG(t, spec.imgSize, spec.fillColor)
	evt := fakeCDPMessage{
		Method:    "Page.screencastFrame",
		SessionID: "session-1",
		Params: map[string]any{
			"data":      base64.StdEncoding.EncodeToString(pngData),
			"sessionId": spec.seq,
			"metadata": map[string]any{
				"deviceWidth":  spec.metaSize.X,
				"deviceHeight": spec.metaSize.Y,
				"timestamp":    float64(spec.seq),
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

func TestScreencastUsesPNGFormatWhenRequested(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	fake := newFakeCDPServer(t, color.RGBA{R: 224, G: 32, B: 32, A: 255})
	client := chrome.NewClient(fake.srv.URL)
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}

	if _, err := client.StartCaptureWithOptions(ctx, chrome.CaptureOptions{
		Format:             chrome.ScreencastFormatPNG,
		FirstFrameFallback: time.Second,
	}); err != nil {
		t.Fatalf("StartCaptureWithOptions(png) error = %v", err)
	}

	select {
	case params := <-fake.startParams:
		if got, _ := params["format"].(string); got != "png" {
			t.Fatalf("Page.startScreencast format = %q, want png", got)
		}
		if _, hasQuality := params["quality"]; hasQuality {
			t.Fatalf("Page.startScreencast png unexpectedly set quality: %+v", params)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Page.startScreencast params")
	}
}

func TestScreencastAcksFirstAndDropsStaleFrames(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	fake := newFakeCDPServer(t, color.RGBA{R: 10, G: 10, B: 10, A: 255})
	client := chrome.NewClient(fake.srv.URL)
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}

	frames, err := client.StartCaptureWithOptions(ctx, chrome.CaptureOptions{
		FirstFrameFallback: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartCaptureWithOptions() error = %v", err)
	}

	<-fake.startCh
	colors := []color.RGBA{
		{R: 10, G: 0, B: 0, A: 255},
		{R: 50, G: 0, B: 0, A: 255},
		{R: 100, G: 0, B: 0, A: 255},
		{R: 150, G: 0, B: 0, A: 255},
		{R: 240, G: 20, B: 30, A: 255},
	}
	burstScreencastAndAssertAcks(t, ctx, fake, colors)

	deadline := time.After(2 * time.Second)
	var received int
	for {
		select {
		case frame := <-frames:
			received++
			got := sampleCenterColor(frame)
			if got.R == 240 && got.G == 20 && got.B == 30 {
				if received >= len(colors) {
					t.Fatalf("received %d frames for burst of %d, expected stale frames to be dropped", received, len(colors))
				}
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for latest frame RGB (240,20,30) after receiving %d frames", received)
		}
	}
}

func burstScreencastAndAssertAcks(t *testing.T, ctx context.Context, fake *fakeCDPServer, colors []color.RGBA) {
	t.Helper()
	for i, c := range colors {
		seq := int64(i + 1)
		fake.sendScreencastFrame(t, ctx, seq, c)
		select {
		case gotAck := <-fake.ackCh:
			if gotAck != seq {
				t.Fatalf("ack sessionId = %d, want %d", gotAck, seq)
			}
		case <-time.After(1 * time.Second):
			t.Fatalf("timed out waiting for immediate ScreencastFrameAck for seq %d", seq)
		}
	}
}

func TestScreencastStaticPageScreenshotFallback(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	fake := newFakeCDPServer(t, color.RGBA{R: 25, G: 90, B: 230, A: 255})
	client := chrome.NewClient(fake.srv.URL)
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}

	frames, err := client.StartCaptureWithOptions(ctx, chrome.CaptureOptions{
		FirstFrameFallback: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("StartCaptureWithOptions() error = %v", err)
	}

	select {
	case frame := <-frames:
		got := sampleCenterColor(frame)
		if got.R != 25 || got.G != 90 || got.B != 230 {
			t.Fatalf("fallback frame RGB = (%d,%d,%d), want (25,90,230)", got.R, got.G, got.B)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for static-page screenshot fallback frame")
	}
}

func TestClientStartCaptureRealStaticPage(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome screencast test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!doctype html><html><body style="margin:0;background:#e02020;"></body></html>`))
	}))
	defer srv.Close()

	client := startRealChromiumClient(t, ctx, srv.URL)
	frames, err := client.StartCapture(ctx)
	if err != nil {
		t.Fatalf("StartCapture() error = %v", err)
	}
	waitForChannelColor(t, frames, func(c color.RGBA) bool {
		return c.R > 180 && c.G < 70 && c.B < 70
	})
}

func encodeSolidPNG(t *testing.T, size image.Point, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, size.X, size.Y))
	for y := range size.Y {
		for x := range size.X {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode error = %v", err)
	}
	return buf.Bytes()
}

func TestCaptureRebindsScreencastOnFocusSwitchRealChromium(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome capture rebind test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/blue" {
			_, _ = w.Write([]byte(`<!doctype html><html><body style="margin:0;background:#2040e0;"></body></html>`))
			return
		}
		_, _ = w.Write([]byte(`<!doctype html><html><body style="margin:0;background:#e02020;"></body></html>`))
	}))
	defer srv.Close()

	client := startRealChromiumClient(t, ctx, srv.URL+"/red")
	tab1 := client.FocusedPageID()
	frames, err := client.StartCapture(ctx)
	if err != nil {
		t.Fatalf("StartCapture() error = %v", err)
	}

	waitForChannelColor(t, frames, func(c color.RGBA) bool { return c.R > 180 && c.G < 70 && c.B < 70 })
	if _, err := client.NewTab(ctx, srv.URL+"/blue"); err != nil {
		t.Fatalf("NewTab(/blue) error = %v", err)
	}
	waitForChannelColor(t, frames, func(c color.RGBA) bool { return c.R < 80 && c.G < 110 && c.B > 170 })
	if err := client.SelectPage(ctx, tab1); err != nil {
		t.Fatalf("SelectPage(tab1) error = %v", err)
	}
	waitForChannelColor(t, frames, func(c color.RGBA) bool { return c.R > 180 && c.G < 70 && c.B < 70 })
}

func waitForChannelColor(t *testing.T, frames <-chan chrome.CapturedFrame, match func(color.RGBA) bool) {
	t.Helper()
	deadline := time.After(6 * time.Second)
	for {
		select {
		case frame, ok := <-frames:
			if !ok {
				t.Fatal("frames channel closed before matching color")
			}
			if match(sampleCenterColor(frame)) {
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for expected color on capture stream")
		}
	}
}

func TestScreencastDropsStaleMismatchedFrameAndFallsBack(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	fake := newFakeCDPServer(t, color.RGBA{R: 20, G: 210, B: 60, A: 255})
	fake.screenshotPNG = encodeSolidPNG(t, image.Pt(64, 48), color.RGBA{R: 20, G: 210, B: 60, A: 255})

	client := chrome.NewClient(fake.srv.URL)
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}
	if err := client.SetViewport(ctx, protocol.ResizeEvent{Width: 64, Height: 48, DeviceScaleFactor: 1}); err != nil {
		t.Fatalf("SetViewport() error = %v", err)
	}

	frames, err := client.StartCaptureWithOptions(ctx, chrome.CaptureOptions{
		FirstFrameFallback: 150 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("StartCaptureWithOptions() error = %v", err)
	}
	<-fake.startCh

	fake.sendSizedScreencastFrame(t, ctx, fakeScreencastSpec{
		seq:       1,
		imgSize:   image.Pt(32, 24),
		metaSize:  image.Pt(32, 24),
		fillColor: color.RGBA{R: 220, G: 20, B: 20, A: 255},
	})
	select {
	case ack := <-fake.ackCh:
		if ack != 1 {
			t.Fatalf("ack = %d, want 1", ack)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for ack on stale screencast frame")
	}

	select {
	case frame := <-frames:
		if frame.Width != 64 || frame.Height != 48 {
			t.Fatalf("first published frame = %dx%d, want 64x48 fallback", frame.Width, frame.Height)
		}
		got := sampleCenterColor(frame)
		if got.R != 20 || got.G != 210 || got.B != 60 {
			t.Fatalf("fallback color = (%d,%d,%d), want green (20,210,60)", got.R, got.G, got.B)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for fallback frame after stale screencast")
	}
}

func TestCaptureLargeViewportUncroppedAcrossAttachPreemptAndTabSwitchRealChromium(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome large-viewport capture test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.URL.Path == "/green" {
			_, _ = w.Write([]byte(`<!doctype html><html><body style="margin:0;background:rgb(0,255,0)"></body></html>`))
			return
		}
		_, _ = w.Write([]byte(`<!doctype html><html><body style="margin:0;background:white">
			<div style="width:200px;height:100px;margin:100px auto;background:rgb(255,0,0)"></div>
			<div style="position:fixed;right:0;bottom:0;width:50px;height:50px;background:rgb(0,0,255)"></div>
		</body></html>`))
	}))
	defer srv.Close()

	proc := chrome.NewProcess(chrome.ProcessConfig{
		CDPAddr:     "127.0.0.1:0",
		UserDataDir: t.TempDir(),
		InitialURL:  srv.URL + "/page",
	})
	if err := proc.Start(ctx); err != nil {
		t.Fatalf("Process.Start() error = %v", err)
	}
	t.Cleanup(func() { _ = proc.Close() })

	wantVP := protocol.ResizeEvent{Width: 2200, Height: 1200, DeviceScaleFactor: 1}
	tab1 := verifyAttachAndTabSwitchViewport(t, ctx, attachViewportCheck{
		wsURL:    proc.BrowserWSURL(),
		greenURL: srv.URL + "/green",
		vp:       wantVP,
	})
	runReconnectViewportCheck(t, ctx, reconnectViewportCheck{wsURL: proc.BrowserWSURL(), target: tab1, vp: wantVP})
}

type attachViewportCheck struct {
	wsURL    string
	greenURL string
	vp       protocol.ResizeEvent
}

func verifyAttachAndTabSwitchViewport(t *testing.T, ctx context.Context, cfg attachViewportCheck) string {
	t.Helper()
	client := chrome.NewClient(cfg.wsURL)
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}
	defer client.Close()

	if err := client.SetViewport(ctx, cfg.vp); err != nil {
		t.Fatalf("SetViewport() error = %v", err)
	}
	tab1 := client.FocusedPageID()
	frames, err := client.StartCapture(ctx)
	if err != nil {
		t.Fatalf("StartCapture() error = %v", err)
	}

	waitForUncroppedRedBlueFrame(t, frames, largeFrameWait{stage: "initial attach", vp: cfg.vp})
	if _, err := client.NewTab(ctx, cfg.greenURL); err != nil {
		t.Fatalf("NewTab() error = %v", err)
	}
	waitForGreenLargeFrame(t, frames, cfg.vp)

	if err := client.SelectPage(ctx, tab1); err != nil {
		t.Fatalf("SelectPage(tab1) error = %v", err)
	}
	waitForUncroppedRedBlueFrame(t, frames, largeFrameWait{stage: "tab switch back to tab1", vp: cfg.vp})
	return tab1
}

type largeFrameWait struct {
	stage string
	vp    protocol.ResizeEvent
}

func waitForGreenLargeFrame(t *testing.T, frames <-chan chrome.CapturedFrame, vp protocol.ResizeEvent) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case f, ok := <-frames:
			if !ok {
				t.Fatal("frames closed waiting for green tab")
			}
			if f.Width != vp.Width || f.Height != vp.Height {
				t.Fatalf("NewTab frame = %dx%d, want %dx%d", f.Width, f.Height, vp.Width, vp.Height)
			}
			c := sampleCenterColor(f)
			if c.G > 180 && c.R < 70 && c.B < 70 {
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for green NewTab frame")
		}
	}
}

func waitForUncroppedRedBlueFrame(t *testing.T, frames <-chan chrome.CapturedFrame, want largeFrameWait) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	var lastMsg string
	for {
		select {
		case f, ok := <-frames:
			if !ok {
				t.Fatalf("%s: frames closed before receiving painted frame (%s)", want.stage, lastMsg)
			}
			if f.Width != want.vp.Width || f.Height != want.vp.Height {
				t.Fatalf("%s: frame dims = %dx%d, want %dx%d", want.stage, f.Width, f.Height, want.vp.Width, want.vp.Height)
			}
			matched, diag := checkRedBluePixels(f)
			if matched {
				return
			}
			lastMsg = diag
		case <-deadline:
			t.Fatalf("%s: timed out waiting for uncropped red/blue frame (last: %s)", want.stage, lastMsg)
		}
	}
}

func checkRedBluePixels(f chrome.CapturedFrame) (bool, string) {
	centerOff := (150*f.Width + (f.Width / 2)) * 4
	brOff := ((f.Height-10)*f.Width + (f.Width - 10)) * 4
	okRed := f.Data[centerOff] >= 180 && f.Data[centerOff+1] <= 70 && f.Data[centerOff+2] <= 70
	okBlue := f.Data[brOff+2] >= 180 && f.Data[brOff] <= 70 && f.Data[brOff+1] <= 70
	diag := fmt.Sprintf("center=(%d,%d,%d) br=(%d,%d,%d)",
		f.Data[centerOff], f.Data[centerOff+1], f.Data[centerOff+2],
		f.Data[brOff], f.Data[brOff+1], f.Data[brOff+2])
	return okRed && okBlue, diag
}

type reconnectViewportCheck struct {
	wsURL  string
	target string
	vp     protocol.ResizeEvent
}

func runReconnectViewportCheck(t *testing.T, ctx context.Context, cfg reconnectViewportCheck) {
	t.Helper()
	client := chrome.NewClientWithConfig(chrome.ClientConfig{
		CDPAddr:        cfg.wsURL,
		PreferredFocus: cfg.target,
	})
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("reconnect Connect() error = %v", err)
	}
	defer client.Close()

	if err := client.SetViewport(ctx, cfg.vp); err != nil {
		t.Fatalf("reconnect SetViewport() error = %v", err)
	}
	frames, err := client.StartCapture(ctx)
	if err != nil {
		t.Fatalf("reconnect StartCapture() error = %v", err)
	}
	waitForUncroppedRedBlueFrame(t, frames, largeFrameWait{stage: "immediate reconnect", vp: cfg.vp})
}

func TestCapturePopulatesCapturedAtForScreencastAndScreenshots(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	fake := newFakeCDPServer(t, color.RGBA{R: 30, G: 120, B: 200, A: 255})
	client := chrome.NewClient(fake.srv.URL)
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}

	beforeShot := time.Now()
	shot, err := client.CaptureScreenshot(ctx)
	if err != nil {
		t.Fatalf("CaptureScreenshot() error = %v", err)
	}
	if shot.CapturedAt.IsZero() || shot.CapturedAt.Before(beforeShot) || shot.CapturedAt.After(time.Now()) {
		t.Fatalf("CaptureScreenshot().CapturedAt = %v, want within [%v, now]", shot.CapturedAt, beforeShot)
	}

	frames, err := client.StartCaptureWithOptions(ctx, chrome.CaptureOptions{
		FirstFrameFallback: 2 * time.Second,
		IdleLossless:       true,
		IdleLosslessDelay:  30 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("StartCaptureWithOptions() error = %v", err)
	}
	<-fake.startCh

	beforeEvt := time.Now()
	fake.sendScreencastFrame(t, ctx, 1, color.RGBA{R: 200, G: 40, B: 40, A: 255})

	var gotMotion, gotPNG bool
	deadline := time.After(2 * time.Second)
	for !gotMotion || !gotPNG {
		select {
		case f := <-frames:
			if f.CapturedAt.IsZero() || f.CapturedAt.Before(beforeEvt) || f.CapturedAt.After(time.Now()) {
				t.Fatalf("captured frame CapturedAt = %v, want within [%v, now]", f.CapturedAt, beforeEvt)
			}
			if len(f.PNG) > 0 {
				gotPNG = true
			} else {
				gotMotion = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for motion=%v png=%v frames", gotMotion, gotPNG)
		}
	}
}

func TestStartScreencastAppliesPhysicalBoundsAndUpdatesOnResize(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	fake := newFakeCDPServer(t, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	client := chrome.NewClient(fake.srv.URL)
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}
	if err := client.SetViewport(ctx, protocol.ResizeEvent{Width: 600, Height: 400, DeviceScaleFactor: 2}); err != nil {
		t.Fatalf("SetViewport() error = %v", err)
	}
	if _, err := client.StartCapture(ctx); err != nil {
		t.Fatalf("StartCapture() error = %v", err)
	}

	first := <-fake.startParams
	if gotW, gotH := first["maxWidth"], first["maxHeight"]; gotW != float64(1200) || gotH != float64(800) {
		t.Fatalf("initial startScreencast max=(%v,%v), want (1200,800)", gotW, gotH)
	}

	if err := client.SetViewport(ctx, protocol.ResizeEvent{Width: 900, Height: 500, DeviceScaleFactor: 2}); err != nil {
		t.Fatalf("SetViewport(resize) error = %v", err)
	}
	select {
	case resized := <-fake.startParams:
		if gotW, gotH := resized["maxWidth"], resized["maxHeight"]; gotW != float64(1800) || gotH != float64(1000) {
			t.Fatalf("resized startScreencast max=(%v,%v), want (1800,1000)", gotW, gotH)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for restarted Page.startScreencast after viewport resize")
	}
}

func TestCaptureHiDPIDPR2ScreencastMatchesRetinaPhysicalSizeRealChromium(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chromium HiDPI screencast test in short mode")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><body style="margin:0;background:#104080;color:#fff;font-size:24px;">HiDPI Native Screencast</body></html>`))
	}))
	defer srv.Close()

	proc := chrome.NewProcess(chrome.ProcessConfig{
		UserDataDir: t.TempDir(),
		InitialURL:  srv.URL,
	})
	t.Cleanup(func() { _ = proc.Close() })
	if err := proc.Start(ctx); err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	client := chrome.NewClient(proc.BrowserWSURL())
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}
	if err := client.SetViewport(ctx, protocol.ResizeEvent{Width: 600, Height: 400, DeviceScaleFactor: 2}); err != nil {
		t.Fatalf("SetViewport() error = %v", err)
	}

	// Long fallback and HiDPISettleDelay ensure we receive the raw screencast frame, not a settle screenshot.
	frames, err := client.StartCaptureWithOptions(ctx, chrome.CaptureOptions{
		FirstFrameFallback: 10 * time.Second,
		HiDPISettleDelay:   10 * time.Second,
		Format:             chrome.ScreencastFormatPNG,
	})
	if err != nil {
		t.Fatalf("StartCaptureWithOptions() error = %v", err)
	}
	if err := client.Reload(ctx); err != nil {
		t.Fatalf("Reload() error = %v", err)
	}

	select {
	case frame := <-frames:
		if frame.Width != 1200 || frame.Height != 800 {
			t.Fatalf("HiDPI dpr=2 screencast frame = %dx%d, want native 1200x800", frame.Width, frame.Height)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for native 2x HiDPI screencast frame")
	}
}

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

	// Valid scaled motion frame (120x75, CSS meta 80x50) must be accepted and tagged MotionScaled.
	fake.sendSizedScreencastFrame(t, ctx, fakeScreencastSpec{
		seq:       2,
		imgSize:   image.Pt(120, 75),
		metaSize:  image.Pt(80, 50),
		fillColor: color.RGBA{R: 30, G: 90, B: 220, A: 255},
	})
	<-fake.ackCh

	motion := waitCaptureFrame(t, frames)
	if motion.Width != 120 || motion.Height != 75 || len(motion.PNG) != 0 || !motion.MotionScaled {
		t.Fatalf("scaled motion frame = %dx%d png=%d motionScaled=%v, want 120x75 RGBA MotionScaled=true",
			motion.Width, motion.Height, len(motion.PNG), motion.MotionScaled)
	}

	// When motion pauses, idle lossless PNG refinement restores full native 160x100 PNG (MotionScaled=false).
	settled := waitCaptureFrame(t, frames)
	if settled.Width != 160 || settled.Height != 100 || !bytes.Equal(settled.PNG, nativePNG) || settled.MotionScaled {
		t.Fatalf("settled frame = %dx%d pngLen=%d motionScaled=%v, want native 160x100 PNG",
			settled.Width, settled.Height, len(settled.PNG), settled.MotionScaled)
	}

	// A subsequent congestion-scaled motion frame after idle settle must NOT be swallowed by holdIfSettled.
	fake.sendSizedScreencastFrame(t, ctx, fakeScreencastSpec{
		seq:       3,
		imgSize:   image.Pt(120, 75),
		metaSize:  image.Pt(80, 50),
		fillColor: color.RGBA{R: 200, G: 80, B: 20, A: 255},
	})
	<-fake.ackCh
	postSettleMotion := waitCaptureFrame(t, frames)
	if postSettleMotion.Width != 120 || postSettleMotion.Height != 75 || len(postSettleMotion.PNG) != 0 || !postSettleMotion.MotionScaled {
		t.Fatalf("post-settle scaled motion frame = %dx%d png=%d motionScaled=%v, want immediate 120x75 RGBA MotionScaled=true",
			postSettleMotion.Width, postSettleMotion.Height, len(postSettleMotion.PNG), postSettleMotion.MotionScaled)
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
