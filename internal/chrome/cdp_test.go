package chrome_test

import (
	"context"
	json "encoding/json/v2"
	"image/color"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/protocol"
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
	if frame.Width <= 0 || frame.Height <= 0 {
		t.Fatalf("unexpected frame dimensions: %dx%d", frame.Width, frame.Height)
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

type stateWaiter struct {
	client *chrome.Client
	ch     <-chan protocol.WorkspaceState
}

func startRealChromiumClient(t *testing.T, ctx context.Context, initialURL string) *chrome.Client {
	t.Helper()
	proc := chrome.NewProcess(chrome.ProcessConfig{
		UserDataDir:   filepath.Join(t.TempDir(), "profile"),
		InitialURL:    initialURL,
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
	return client
}

func waitForWorkspaceState(t *testing.T, w stateWaiter, pred func(protocol.WorkspaceState) bool) {
	t.Helper()
	if pred(w.client.WorkspaceState()) {
		return
	}
	deadline := time.After(5 * time.Second)
	for {
		select {
		case s := <-w.ch:
			if pred(s) {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for WorkspaceState, last = %+v", w.client.WorkspaceState())
		}
	}
}

func hasPageID(s protocol.WorkspaceState, id string) bool {
	for _, p := range s.Pages {
		if p.PageID == id {
			return true
		}
	}
	return false
}

type fakeCDPTarget struct {
	TargetID string `json:"targetId"`
	Type     string `json:"type"`
	Title    string `json:"title,omitempty"`
	URL      string `json:"url,omitempty"`
	OpenerID string `json:"openerId,omitempty"`
}

func startFakeLifecycleCDPServer(t *testing.T, targets []fakeCDPTarget, pushCh <-chan map[string]any) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		go pumpFakeCDPEvents(r.Context(), conn, pushCh)
		serveFakeCDPRequests(r.Context(), conn, targets)
	}))
}

func pumpFakeCDPEvents(ctx context.Context, conn *websocket.Conn, pushCh <-chan map[string]any) {
	if pushCh == nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case evt, ok := <-pushCh:
			if !ok {
				return
			}
			raw, _ := json.Marshal(evt)
			if conn.Write(ctx, websocket.MessageText, raw) != nil {
				return
			}
		}
	}
}

func serveFakeCDPRequests(ctx context.Context, conn *websocket.Conn, targets []fakeCDPTarget) {
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var req struct {
			ID     int64          `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if json.Unmarshal(data, &req) != nil {
			return
		}
		result := fakeCDPMethodResult(req.Method, req.Params, targets)
		resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
		if conn.Write(ctx, websocket.MessageText, resp) != nil {
			return
		}
	}
}

func fakeCDPMethodResult(method string, params map[string]any, targets []fakeCDPTarget) map[string]any {
	switch method {
	case "Target.getTargets":
		return map[string]any{"targetInfos": targets}
	case "Target.attachToTarget":
		tid, _ := params["targetId"].(string)
		return map[string]any{"sessionId": "sess-" + tid}
	default:
		return map[string]any{}
	}
}
