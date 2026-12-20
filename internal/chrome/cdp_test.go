package chrome_test

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"image/color"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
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

func TestClientMultiTabNavigationAndHistoryRealChromium(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome multi-tab CDP test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	srv := newMultiPageColorServer(t)
	client := startRealChromiumClient(t, ctx, "")
	stateCh, unsub := client.WatchState()
	defer unsub()
	waiter := stateWaiter{client: client, ch: stateCh}

	tab1 := client.FocusedPageID()
	exerciseHistoryNavigation(t, ctx, navTestEnv{client: client, waiter: waiter, baseURL: srv.URL, tab1: tab1})
	exerciseMultiTabLifecycle(t, ctx, navTestEnv{client: client, waiter: waiter, baseURL: srv.URL, tab1: tab1})
}

type stateWaiter struct {
	client *chrome.Client
	ch     <-chan protocol.WorkspaceState
}

type navTestEnv struct {
	client  *chrome.Client
	waiter  stateWaiter
	baseURL string
	tab1    string
}

type pageMatch struct {
	pageID      string
	titleSubstr string
	urlSubstr   string
}

func newMultiPageColorServer(t *testing.T) *httptest.Server {
	t.Helper()
	var reloads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/one":
			_, _ = w.Write([]byte(`<!doctype html><html><head><title>Page One</title></head><body style="margin:0;background:#e02020;"></body></html>`))
		case "/two":
			n := reloads.Add(1)
			_, _ = fmt.Fprintf(w, `<!doctype html><html><head><title>Page Two #%d</title></head><body style="margin:0;background:#10c020;"></body></html>`, n)
		case "/three":
			_, _ = w.Write([]byte(`<!doctype html><html><head><title>Page Three</title></head><body style="margin:0;background:#2040e0;"></body></html>`))
		default:
			_, _ = w.Write([]byte(`<!doctype html><html><head><title>Home</title></head><body></body></html>`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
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

func exerciseHistoryNavigation(t *testing.T, ctx context.Context, env navTestEnv) {
	t.Helper()
	if err := env.client.Navigate(ctx, env.baseURL+"/one"); err != nil {
		t.Fatalf("Navigate(/one) error = %v", err)
	}
	waitForWorkspaceState(t, env.waiter, func(s protocol.WorkspaceState) bool {
		return focusedPageMatches(s, pageMatch{env.tab1, "Page One", "/one"})
	})
	if err := env.client.Navigate(ctx, env.baseURL+"/two"); err != nil {
		t.Fatalf("Navigate(/two) error = %v", err)
	}
	waitForWorkspaceState(t, env.waiter, func(s protocol.WorkspaceState) bool {
		return focusedPageMatches(s, pageMatch{env.tab1, "Page Two #1", "/two"})
	})
	if err := env.client.Reload(ctx); err != nil {
		t.Fatalf("Reload() error = %v", err)
	}
	waitForWorkspaceState(t, env.waiter, func(s protocol.WorkspaceState) bool {
		return focusedPageMatches(s, pageMatch{env.tab1, "Page Two #2", "/two"})
	})
	if err := env.client.Back(ctx); err != nil {
		t.Fatalf("Back() error = %v", err)
	}
	waitForWorkspaceState(t, env.waiter, func(s protocol.WorkspaceState) bool {
		return focusedPageMatches(s, pageMatch{env.tab1, "Page One", "/one"})
	})
	if err := env.client.Forward(ctx); err != nil {
		t.Fatalf("Forward() error = %v", err)
	}
	waitForWorkspaceState(t, env.waiter, func(s protocol.WorkspaceState) bool {
		return focusedPageMatches(s, pageMatch{env.tab1, "Page Two", "/two"})
	})
}

func exerciseMultiTabLifecycle(t *testing.T, ctx context.Context, env navTestEnv) {
	t.Helper()
	tab2, err := env.client.NewTab(ctx, env.baseURL+"/three")
	if err != nil {
		t.Fatalf("NewTab(/three) error = %v", err)
	}
	waitForWorkspaceState(t, env.waiter, func(s protocol.WorkspaceState) bool {
		return len(s.Pages) == 2 && focusedPageMatches(s, pageMatch{tab2, "Page Three", "/three"})
	})
	waitForColorFrame(t, ctx, func() (chrome.CapturedFrame, error) {
		return env.client.CaptureScreenshot(ctx)
	}, func(c color.RGBA) bool { return c.R < 80 && c.G < 110 && c.B > 170 })

	if err := env.client.SelectPage(ctx, env.tab1); err != nil {
		t.Fatalf("SelectPage(tab1) error = %v", err)
	}
	waitForColorFrame(t, ctx, func() (chrome.CapturedFrame, error) {
		return env.client.CaptureScreenshot(ctx)
	}, func(c color.RGBA) bool { return c.R < 80 && c.G > 150 && c.B < 80 })

	if err := env.client.CloseTab(ctx, tab2); err != nil {
		t.Fatalf("CloseTab(tab2) error = %v", err)
	}
	waitForWorkspaceState(t, env.waiter, func(s protocol.WorkspaceState) bool {
		return len(s.Pages) == 1 && s.FocusedPageID == env.tab1
	})
	if err := env.client.CloseTab(ctx, env.tab1); err != nil {
		t.Fatalf("CloseTab(last tab) error = %v", err)
	}
	waitForWorkspaceState(t, env.waiter, func(s protocol.WorkspaceState) bool {
		return len(s.Pages) == 1 && s.FocusedPageID != "" && s.FocusedPageID != env.tab1
	})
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

func focusedPageMatches(s protocol.WorkspaceState, want pageMatch) bool {
	if s.FocusedPageID != want.pageID {
		return false
	}
	for _, p := range s.Pages {
		if p.PageID == want.pageID {
			return strings.Contains(p.Title, want.titleSubstr) && strings.Contains(p.URL, want.urlSubstr)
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

func TestClientIgnoresAgentSpacePopup(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	pushCh := make(chan map[string]any, 4)
	srv := startFakeLifecycleCDPServer(t, []fakeCDPTarget{
		{TargetID: "page-user", Type: "page", Title: "User", URL: "https://user.test"},
	}, pushCh)
	defer srv.Close()

	proxy := chrome.NewProxy(chrome.ProxyConfig{})
	client := chrome.NewClientWithConfig(chrome.ClientConfig{
		CDPAddr: "ws" + strings.TrimPrefix(srv.URL, "http"),
		Proxy:   proxy,
	})
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}

	stateCh, unsub := client.WatchState()
	defer unsub()
	proxy.RegisterAgentPage("agent", protocol.PageSummary{
		PageID: "page-agent",
		URL:    "https://agent.test",
	})
	waitForWorkspaceState(t, stateWaiter{client: client, ch: stateCh}, func(s protocol.WorkspaceState) bool {
		return hasPageID(s, "page-agent")
	})

	pushCh <- map[string]any{
		"method": "Target.targetCreated",
		"params": map[string]any{
			"targetInfo": fakeCDPTarget{
				TargetID: "page-agent-popup", Type: "page", OpenerID: "page-agent", URL: "https://agent.test/popup",
			},
		},
	}
	pushCh <- map[string]any{
		"method": "Target.targetCreated",
		"params": map[string]any{
			"targetInfo": fakeCDPTarget{
				TargetID: "page-user-popup", Type: "page", OpenerID: "page-user", URL: "https://user.test/popup",
			},
		},
	}

	waitForWorkspaceState(t, stateWaiter{client: client, ch: stateCh}, func(s protocol.WorkspaceState) bool {
		return hasPageID(s, "page-user-popup")
	})
	if hasPageID(client.WorkspaceState(), "page-agent-popup") {
		t.Fatalf("agent popup was hijacked into WorkspaceState: %+v", client.WorkspaceState())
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

func TestClientConnectDiscoversAllUserTabsAndPreservesFocus(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	srv := startFakeLifecycleCDPServer(t, []fakeCDPTarget{
		{TargetID: "page-1", Type: "page", Title: "One", URL: "https://one.test"},
		{TargetID: "page-agent", Type: "page", Title: "Agent", URL: "https://agent.test"},
		{TargetID: "page-2", Type: "page", Title: "Two", URL: "https://two.test"},
		{TargetID: "sw-1", Type: "service_worker", URL: "https://one.test/sw.js"},
	}, nil)
	defer srv.Close()

	proxy := chrome.NewProxy(chrome.ProxyConfig{})
	proxy.RegisterAgentPage("agent", protocol.PageSummary{
		PageID: "page-agent",
		Title:  "Agent",
		URL:    "https://agent.test",
	})
	client := chrome.NewClientWithConfig(chrome.ClientConfig{
		CDPAddr:        "ws" + strings.TrimPrefix(srv.URL, "http"),
		Proxy:          proxy,
		PreferredFocus: "page-2",
	})
	t.Cleanup(func() { _ = client.Close() })

	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}

	state := client.WorkspaceState()
	if state.FocusedPageID != "page-2" {
		t.Fatalf("FocusedPageID = %q, want page-2", state.FocusedPageID)
	}
	var userPages []string
	for _, p := range state.Pages {
		if p.Kind == protocol.WorkspaceUser {
			userPages = append(userPages, p.PageID)
		}
	}
	if len(userPages) != 2 || !hasPageID(state, "page-1") || !hasPageID(state, "page-2") {
		t.Fatalf("User pages = %v (all=%+v), want both page-1 and page-2", userPages, state.Pages)
	}
}
