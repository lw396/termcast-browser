package chrome_test

import (
	"context"
	json "encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/protocol"
)

type recordedCDPCommand struct {
	Method    string         `json:"method"`
	SessionID string         `json:"sessionId"`
	Params    map[string]any `json:"params"`
}

func TestClientInputAndViewportDispatchCDPCommands(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	var mu sync.Mutex
	var recorded []recordedCDPCommand
	srv := startFakeInputCDPServer(t, func(cmd recordedCDPCommand) {
		mu.Lock()
		recorded = append(recorded, cmd)
		mu.Unlock()
	})
	defer srv.Close()

	client := chrome.NewClient("ws" + strings.TrimPrefix(srv.URL, "http"))
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}

	dispatchSampleInputsAndViewport(t, ctx, client)

	mu.Lock()
	cmds := append([]recordedCDPCommand(nil), recorded...)
	mu.Unlock()
	assertSampleCDPCommands(t, cmds)
}

func dispatchSampleInputsAndViewport(t *testing.T, ctx context.Context, client *chrome.Client) {
	t.Helper()
	if err := client.DispatchMouse(ctx, protocol.MouseEvent{
		Action: protocol.MouseDown, Button: protocol.MouseButtonLeft, X: 120, Y: 80, Modifiers: protocol.ModShift,
	}); err != nil {
		t.Fatalf("DispatchMouse(down) error = %v", err)
	}
	if err := client.DispatchMouse(ctx, protocol.MouseEvent{
		Action: protocol.MouseWheel, X: 120, Y: 80, DeltaY: 120,
	}); err != nil {
		t.Fatalf("DispatchMouse(wheel) error = %v", err)
	}
	if err := client.DispatchKey(ctx, protocol.KeyEvent{
		Action: protocol.KeyDown, Key: "c", Code: "KeyC", Modifiers: protocol.ModCtrl,
	}); err != nil {
		t.Fatalf("DispatchKey(Ctrl+C) error = %v", err)
	}
	if err := client.DispatchKey(ctx, protocol.KeyEvent{
		Action: protocol.KeyRepeat, Key: "a", Code: "KeyA", Text: "a",
	}); err != nil {
		t.Fatalf("DispatchKey(repeat) error = %v", err)
	}
	if err := client.SetViewport(ctx, protocol.ResizeEvent{Width: 640, Height: 480, DeviceScaleFactor: 2}); err != nil {
		t.Fatalf("SetViewport() error = %v", err)
	}
}

func assertSampleCDPCommands(t *testing.T, cmds []recordedCDPCommand) {
	t.Helper()
	if len(cmds) != 6 {
		t.Fatalf("recorded %d commands, want 6: %+v", len(cmds), cmds)
	}
	assertCDPCommand(t, cmds[0], cdpCommandExpect{method: "Input.dispatchMouseEvent", cdpType: "mousePressed", button: "left"})
	if cmds[0].Params["modifiers"] != float64(protocol.ModShift) {
		t.Fatalf("mouse modifiers = %v, want %d", cmds[0].Params["modifiers"], protocol.ModShift)
	}
	assertCDPCommand(t, cmds[1], cdpCommandExpect{method: "Input.dispatchMouseEvent", cdpType: "mouseWheel"})
	if cmds[1].Params["deltaY"] != float64(120) {
		t.Fatalf("wheel deltaY = %v, want 120", cmds[1].Params["deltaY"])
	}
	assertCDPCommand(t, cmds[2], cdpCommandExpect{method: "Input.dispatchKeyEvent", cdpType: "keyDown"})
	if cmds[2].Params["key"] != "c" || cmds[2].Params["modifiers"] != float64(protocol.ModCtrl) {
		t.Fatalf("ctrl+c params = %+v", cmds[2].Params)
	}
	if cmds[3].Params["autoRepeat"] != true || cmds[3].Params["text"] != "a" {
		t.Fatalf("repeat key params = %+v", cmds[3].Params)
	}
	bounds, _ := cmds[4].Params["bounds"].(map[string]any)
	if cmds[4].Method != "Browser.setWindowBounds" || cmds[4].Params["windowId"] != float64(7) || bounds["left"] != float64(2560) {
		t.Fatalf("HiDPI window bounds command = %+v", cmds[4])
	}
	if cmds[5].Method != "Emulation.setDeviceMetricsOverride" ||
		cmds[5].Params["width"] != float64(640) ||
		cmds[5].Params["height"] != float64(480) ||
		cmds[5].Params["deviceScaleFactor"] != float64(2) {
		t.Fatalf("viewport command = %+v", cmds[5])
	}
}

func TestClientInputAndViewportRealChromium(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chromium input integration test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	page := newInteractiveDOMPage(t)
	client := startRealChromiumClient(t, ctx, page.URL)

	page.waitFor(t, 5*time.Second, func(s domSnapshot) bool { return s.innerWidth > 0 })
	if err := client.SetViewport(ctx, protocol.ResizeEvent{Width: 520, Height: 360}); err != nil {
		t.Fatalf("SetViewport() error = %v", err)
	}
	page.waitFor(t, 5*time.Second, func(s domSnapshot) bool { return s.innerWidth == 520 && s.innerHeight == 360 })

	clickPoint(t, ctx, client, protocol.MouseEvent{X: 80, Y: 50})
	page.waitFor(t, 5*time.Second, func(s domSnapshot) bool { return s.clicks >= 1 })

	for _, evt := range []protocol.KeyEvent{
		{Action: protocol.KeyDown, Key: "h", Code: "KeyH", Text: "h"},
		{Action: protocol.KeyDown, Key: "i", Code: "KeyI", Text: "i"},
		{Action: protocol.KeyDown, Key: "c", Code: "KeyC", Modifiers: protocol.ModCtrl},
		{Action: protocol.KeyDown, Key: "Escape", Code: "Escape"},
	} {
		if err := client.DispatchKey(ctx, evt); err != nil {
			t.Fatalf("DispatchKey(%+v) error = %v", evt, err)
		}
	}
	page.waitFor(t, 5*time.Second, func(s domSnapshot) bool {
		return s.text == "hi" && s.ctrlC && s.escaped
	})
}

func clickPoint(t *testing.T, ctx context.Context, client *chrome.Client, pos protocol.MouseEvent) {
	t.Helper()
	for _, act := range []protocol.MouseAction{protocol.MouseDown, protocol.MouseUp} {
		if err := client.DispatchMouse(ctx, protocol.MouseEvent{
			Action: act, Button: protocol.MouseButtonLeft, X: pos.X, Y: pos.Y,
		}); err != nil {
			t.Fatalf("DispatchMouse(%s) error = %v", act, err)
		}
	}
}

type cdpCommandExpect struct {
	method  string
	cdpType string
	button  string
}

func assertCDPCommand(t *testing.T, cmd recordedCDPCommand, want cdpCommandExpect) {
	t.Helper()
	if cmd.Method != want.method || cmd.SessionID != "sess-1" {
		t.Fatalf("command = %+v, want method=%q session=sess-1", cmd, want.method)
	}
	if want.cdpType != "" && cmd.Params["type"] != want.cdpType {
		t.Fatalf("command type = %v, want %q", cmd.Params["type"], want.cdpType)
	}
	if want.button != "" && cmd.Params["button"] != want.button {
		t.Fatalf("command button = %v, want %q", cmd.Params["button"], want.button)
	}
}

func startFakeInputCDPServer(t *testing.T, onCommand func(recordedCDPCommand)) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()

		for {
			_, raw, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var req struct {
				ID        int64          `json:"id"`
				Method    string         `json:"method"`
				SessionID string         `json:"sessionId"`
				Params    map[string]any `json:"params"`
			}
			if err := json.Unmarshal(raw, &req); err != nil {
				return
			}
			var result any = map[string]any{}
			switch req.Method {
			case "Target.getTargets":
				result = map[string]any{"targetInfos": []map[string]any{
					{"targetId": "page-1", "type": "page", "url": "https://example.test"},
				}}
			case "Target.attachToTarget":
				result = map[string]any{"sessionId": "sess-1"}
			case "Browser.getWindowForTarget":
				result = map[string]any{"windowId": 7}
			case "Target.activateTarget", "Target.setDiscoverTargets", "Page.enable":
			default:
				onCommand(recordedCDPCommand{
					Method:    req.Method,
					SessionID: req.SessionID,
					Params:    req.Params,
				})
			}
			resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
			if err := conn.Write(r.Context(), websocket.MessageText, resp); err != nil {
				return
			}
		}
	}))
}

type domSnapshot struct {
	clicks      int
	text        string
	ctrlC       bool
	escaped     bool
	innerWidth  int
	innerHeight int
}

type interactiveDOMPage struct {
	URL     string
	mu      sync.Mutex
	lastSeq int
	cur     domSnapshot
}

const interactiveDOMHTML = `<!doctype html>
<html>
<body style="margin:0;background:#ffffff;">
<button id="btn" style="position:fixed;left:0;top:0;width:200px;height:120px;">Click</button>
<input id="box" style="position:fixed;left:0;top:140px;width:200px;height:40px;" />
<script>
let seq = 0, clicks = 0, ctrlc = 0, esc = 0;
const box = document.getElementById('box');
function report() {
  seq++;
  const p = new URLSearchParams({
    seq: String(seq), clicks: String(clicks), text: box.value, ctrlc: String(ctrlc),
    esc: String(esc), w: String(window.innerWidth), h: String(window.innerHeight),
  });
  fetch('/report?' + p.toString());
}
document.getElementById('btn').addEventListener('click', () => { clicks++; box.focus(); report(); });
box.addEventListener('input', report);
window.addEventListener('keydown', (e) => {
  if (e.ctrlKey && e.key.toLowerCase() === 'c') { ctrlc = 1; report(); }
  if (e.key === 'Escape') { esc = 1; report(); }
});
window.addEventListener('resize', report);
window.addEventListener('load', report);
</script>
</body>
</html>`

func newInteractiveDOMPage(t *testing.T) *interactiveDOMPage {
	t.Helper()
	page := &interactiveDOMPage{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/report" {
			q := r.URL.Query()
			seq, _ := strconv.Atoi(q.Get("seq"))
			page.mu.Lock()
			if seq >= page.lastSeq {
				page.lastSeq = seq
				page.cur.clicks, _ = strconv.Atoi(q.Get("clicks"))
				page.cur.text = q.Get("text")
				page.cur.ctrlC = q.Get("ctrlc") == "1"
				page.cur.escaped = q.Get("esc") == "1"
				page.cur.innerWidth, _ = strconv.Atoi(q.Get("w"))
				page.cur.innerHeight, _ = strconv.Atoi(q.Get("h"))
			}
			page.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(interactiveDOMHTML))
	}))
	t.Cleanup(srv.Close)
	page.URL = srv.URL
	return page
}

func (p *interactiveDOMPage) waitFor(t *testing.T, timeout time.Duration, pred func(domSnapshot) bool) {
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
	t.Fatalf("timed out waiting for DOM state, last snapshot = %+v", snap)
}

func TestClientSelectAgentPagePreservesViewportAndQueriesLayoutMetrics(t *testing.T) {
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
	if got := client.FocusedPageID(); got != "user-1" {
		t.Fatalf("initial FocusedPageID() = %q, want user-1", got)
	}
	if err := client.SetViewport(ctx, protocol.ResizeEvent{Width: 800, Height: 440}); err != nil {
		t.Fatalf("SetViewport(user) error = %v", err)
	}
	if err := client.SelectPage(ctx, "agent-1"); err != nil {
		t.Fatalf("SelectPage(agent-1) error = %v", err)
	}
	focused, ok := client.FocusedPage()
	if !ok || focused.PageID != "agent-1" || focused.Kind != protocol.WorkspaceAgent || focused.Width != 1200 || focused.Height != 600 {
		t.Fatalf("FocusedPage() = %+v, ok=%v, want 1200x600 agent page", focused, ok)
	}

	if err := client.SetViewport(ctx, protocol.ResizeEvent{Width: 500, Height: 300}); err != nil {
		t.Fatalf("SetViewport(while on agent) error = %v", err)
	}
	if err := client.SelectPage(ctx, "user-1"); err != nil {
		t.Fatalf("SelectPage(user-1) error = %v", err)
	}

	mu.Lock()
	cmds := append([]recordedCDPCommand(nil), recorded...)
	mu.Unlock()
	assertAgentPreservedUserEmulations(t, cmds)
}

func startFakeAgentLayoutCDPServer(t *testing.T, onCmd func(recordedCDPCommand)) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		serveFakeAgentLayoutConn(r.Context(), conn, onCmd)
	}))
}

func serveFakeAgentLayoutConn(ctx context.Context, conn *websocket.Conn, onCmd func(recordedCDPCommand)) {
	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var req struct {
			ID        int64          `json:"id"`
			Method    string         `json:"method"`
			SessionID string         `json:"sessionId"`
			Params    map[string]any `json:"params"`
		}
		if json.Unmarshal(raw, &req) != nil {
			return
		}
		result := fakeAgentLayoutResult(req.Method, req.SessionID, req.Params)
		if result == nil {
			onCmd(recordedCDPCommand{Method: req.Method, SessionID: req.SessionID, Params: req.Params})
			result = map[string]any{}
		}
		resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
		if conn.Write(ctx, websocket.MessageText, resp) != nil {
			return
		}
	}
}

func fakeAgentLayoutResult(method, sessionID string, params map[string]any) map[string]any {
	switch method {
	case "Target.getTargets":
		return map[string]any{"targetInfos": []map[string]any{
			{"targetId": "agent-1", "type": "page", "title": "Agent Task", "url": "https://agent.test"},
			{"targetId": "user-1", "type": "page", "title": "Personal", "url": "about:blank"},
		}}
	case "Target.attachToTarget":
		tid, _ := params["targetId"].(string)
		return map[string]any{"sessionId": "sess-" + tid}
	case "Page.getLayoutMetrics":
		if sessionID == "sess-agent-1" {
			return map[string]any{"cssLayoutViewport": map[string]any{"clientWidth": 1200, "clientHeight": 600}}
		}
		return map[string]any{}
	case "Target.getTargetInfo":
		tid, _ := params["targetId"].(string)
		return map[string]any{"targetInfo": map[string]any{
			"targetId": tid, "type": "page", "title": "Agent Task", "url": "https://agent.test",
		}}
	case "Target.activateTarget", "Target.setDiscoverTargets", "Page.enable":
		return map[string]any{}
	default:
		return nil
	}
}

func assertAgentPreservedUserEmulations(t *testing.T, cmds []recordedCDPCommand) {
	t.Helper()
	var userEmulations []recordedCDPCommand
	for _, cmd := range cmds {
		if cmd.Method != "Emulation.setDeviceMetricsOverride" {
			continue
		}
		if cmd.SessionID == "sess-agent-1" {
			t.Fatalf("forbidden Emulation.setDeviceMetricsOverride sent to Agent Space session: %+v", cmd)
		}
		userEmulations = append(userEmulations, cmd)
	}
	if len(userEmulations) != 2 {
		t.Fatalf("expected 2 User Space emulations, got %+v", userEmulations)
	}
	if userEmulations[1].Params["width"] != float64(500) || userEmulations[1].Params["height"] != float64(300) {
		t.Fatalf("second User Space emulation = %+v, want 500x300", userEmulations[1].Params)
	}
}

func TestDispatchMouseMoveIsAsyncAndNonBlocking(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	gotMove := make(chan recordedCDPCommand, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			wsURL := "ws://" + r.Host + "/devtools/browser/fake"
			_, _ = w.Write([]byte(`{"webSocketDebuggerUrl":"` + wsURL + `"}`))
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var req struct {
				ID        int64          `json:"id"`
				Method    string         `json:"method"`
				SessionID string         `json:"sessionId"`
				Params    map[string]any `json:"params"`
			}
			if err := json.Unmarshal(data, &req); err != nil {
				continue
			}
			if req.Method == "Input.dispatchMouseEvent" && req.Params["type"] == "mouseMoved" {
				// Intentionally do NOT reply to prove MouseMove does not block waiting for a CDP response.
				gotMove <- recordedCDPCommand{Method: req.Method, SessionID: req.SessionID, Params: req.Params}
				continue
			}
			var res map[string]any
			switch req.Method {
			case "Target.getTargets":
				res = map[string]any{"targetInfos": []map[string]any{{"targetId": "p1", "type": "page", "url": "about:blank"}}}
			case "Target.attachToTarget":
				res = map[string]any{"sessionId": "sess-1"}
			default:
				res = map[string]any{}
			}
			reply, _ := json.Marshal(map[string]any{"id": req.ID, "result": res})
			_ = conn.Write(r.Context(), websocket.MessageText, reply)
		}
	}))
	t.Cleanup(srv.Close)

	client := chrome.NewClient(srv.URL)
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}

	moveCtx, moveCancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer moveCancel()
	if err := client.DispatchMouse(moveCtx, protocol.MouseEvent{
		Action: protocol.MouseMove, Button: protocol.MouseButtonLeft, X: 42, Y: 84,
	}); err != nil {
		t.Fatalf("DispatchMouse(MouseMove) error = %v", err)
	}

	select {
	case cmd := <-gotMove:
		if cmd.Params["x"] != float64(42) || cmd.Params["y"] != float64(84) {
			t.Fatalf("mouseMoved params = %+v, want x=42 y=84", cmd.Params)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for async mouseMoved CDP command")
	}
}

