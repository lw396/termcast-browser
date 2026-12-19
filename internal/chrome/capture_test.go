package chrome_test

import (
	"bytes"
	"context"
	"encoding/base64"
	json "encoding/json/v2"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/lw396/termcast-browser/internal/chrome"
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
	screenshotPNG []byte
}

func newFakeCDPServer(t *testing.T, screenshotColor color.RGBA) *fakeCDPServer {
	t.Helper()
	f := &fakeCDPServer{
		ackCh:         make(chan int64, 32),
		startCh:       make(chan struct{}, 1),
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
	var result map[string]any
	switch req.Method {
	case "Target.getTargets":
		result = map[string]any{
			"targetInfos": []map[string]any{
				{"targetId": "page-1", "type": "page", "url": "about:blank"},
			},
		}
	case "Target.attachToTarget":
		result = map[string]any{"sessionId": "session-1"}
	case "Page.startScreencast":
		result = map[string]any{}
		select {
		case f.startCh <- struct{}{}:
		default:
		}
	case "Page.screencastFrameAck":
		if sid, ok := req.Params["sessionId"].(float64); ok {
			f.ackCh <- int64(sid)
		}
		result = map[string]any{}
	case "Page.captureScreenshot":
		result = map[string]any{
			"data": base64.StdEncoding.EncodeToString(f.screenshotPNG),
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
	pngData := encodeSolidPNG(t, image.Pt(16, 16), c)
	evt := fakeCDPMessage{
		Method:    "Page.screencastFrame",
		SessionID: "session-1",
		Params: map[string]any{
			"data":      base64.StdEncoding.EncodeToString(pngData),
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
		Format:             "png",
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

	time.Sleep(40 * time.Millisecond)
	latest := drainLatestFrame(t, frames)
	got := sampleCenterColor(latest)
	if got.R != 240 || got.G != 20 || got.B != 30 {
		t.Fatalf("latest frame RGB = (%d,%d,%d), want (240,20,30)", got.R, got.G, got.B)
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

func drainLatestFrame(t *testing.T, frames <-chan chrome.CapturedFrame) chrome.CapturedFrame {
	t.Helper()
	var latest chrome.CapturedFrame
	select {
	case latest = <-frames:
	case <-time.After(1 * time.Second):
		t.Fatal("timed out reading latest frame")
	}

	extra := 0
	for {
		select {
		case f := <-frames:
			latest = f
			extra++
		default:
			if extra > 1 {
				t.Fatalf("received %d buffered frames after burst, expected stale frames to be dropped", extra+1)
			}
			return latest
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
		Format:             "png",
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

	proc := chrome.NewProcess(chrome.ProcessConfig{
		UserDataDir:   filepath.Join(t.TempDir(), "profile"),
		InitialURL:    srv.URL,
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

	frames, err := client.StartCapture(ctx)
	if err != nil {
		t.Fatalf("StartCapture() error = %v", err)
	}

	deadline := time.After(5 * time.Second)
	for {
		select {
		case frame, ok := <-frames:
			if !ok {
				t.Fatal("frames channel closed before matching frame")
			}
			got := sampleCenterColor(frame)
			if got.R > 180 && got.G < 70 && got.B < 70 {
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for red static page frame from real Chromium")
		}
	}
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

	proc := chrome.NewProcess(chrome.ProcessConfig{
		UserDataDir:   filepath.Join(t.TempDir(), "profile"),
		InitialURL:    srv.URL + "/red",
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

	tab1 := client.FocusedPageID()
	frames, err := client.StartCapture(ctx)
	if err != nil {
		t.Fatalf("StartCapture() error = %v", err)
	}

	waitForChannelColor(t, frames, func(c color.RGBA) bool {
		return c.R > 180 && c.G < 70 && c.B < 70
	})

	if _, err := client.NewTab(ctx, srv.URL+"/blue"); err != nil {
		t.Fatalf("NewTab(/blue) error = %v", err)
	}
	waitForChannelColor(t, frames, func(c color.RGBA) bool {
		return c.R < 80 && c.G < 110 && c.B > 170
	})

	if err := client.SelectPage(ctx, tab1); err != nil {
		t.Fatalf("SelectPage(tab1) error = %v", err)
	}
	waitForChannelColor(t, frames, func(c color.RGBA) bool {
		return c.R > 180 && c.G < 70 && c.B < 70
	})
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
