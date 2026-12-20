package chrome_test

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/protocol"
)

func TestClientInsertTextDispatchesSingleCDPCommand(t *testing.T) {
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

	if err := client.InsertText(ctx, ""); err != nil {
		t.Fatalf("InsertText(empty) error = %v", err)
	}

	wantText := "line1\n第二行 <>&\"'\\!@#$\nline3"
	if err := client.InsertText(ctx, wantText); err != nil {
		t.Fatalf("InsertText() error = %v", err)
	}

	mu.Lock()
	cmds := append([]recordedCDPCommand(nil), recorded...)
	mu.Unlock()

	if len(cmds) != 1 {
		t.Fatalf("recorded %d commands, want 1: %+v", len(cmds), cmds)
	}
	if cmds[0].Method != "Input.insertText" || cmds[0].SessionID != "sess-1" {
		t.Fatalf("command = %+v, want Input.insertText on sess-1", cmds[0])
	}
	if cmds[0].Params["text"] != wantText {
		t.Fatalf("Input.insertText text = %q, want %q", cmds[0].Params["text"], wantText)
	}
}

func TestClientInsertTextRealChromiumMultilineAndCJK(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chromium clipboard test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	page := newClipboardTestPage(t)
	client := startRealChromiumClient(t, ctx, page.URL)

	page.waitFor(t, 5*time.Second, func(s clipboardPageSnapshot) bool { return s.ready })
	if err := client.SetViewport(ctx, protocol.ResizeEvent{Width: 520, Height: 360}); err != nil {
		t.Fatalf("SetViewport() error = %v", err)
	}
	page.waitFor(t, 5*time.Second, func(s clipboardPageSnapshot) bool { return s.width == 520 && s.height == 360 })

	clickPoint(t, ctx, client, protocol.MouseEvent{X: 80, Y: 40})
	page.waitFor(t, 5*time.Second, func(s clipboardPageSnapshot) bool { return s.focused })

	wantText := "第一行 hello\nline 2 <>&\"'\\`~!@#$\n第三行 🚀"
	if err := client.InsertText(ctx, wantText); err != nil {
		t.Fatalf("InsertText() error = %v", err)
	}
	page.waitFor(t, 5*time.Second, func(s clipboardPageSnapshot) bool {
		return s.text == wantText
	})
}

func TestClientStartClipboardFiltersToFocusedSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	sendEvent := make(chan map[string]any, 4)
	var mu sync.Mutex
	var bindingName string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()

		go func() {
			for ev := range sendEvent {
				raw, _ := json.Marshal(ev)
				_ = conn.Write(r.Context(), websocket.MessageText, raw)
			}
		}()

		for {
			_, raw, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var req struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(raw, &req) != nil {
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
			case "Runtime.addBinding":
				if name, _ := req.Params["name"].(string); name != "" {
					mu.Lock()
					bindingName = name
					mu.Unlock()
				}
			}
			resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
			if conn.Write(r.Context(), websocket.MessageText, resp) != nil {
				return
			}
		}
	}))
	defer srv.Close()
	defer close(sendEvent)

	client := chrome.NewClient("ws" + strings.TrimPrefix(srv.URL, "http"))
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}

	watchCtx, watchCancel := context.WithCancel(ctx)
	clipCh, err := client.StartClipboard(watchCtx)
	if err != nil {
		t.Fatalf("StartClipboard() error = %v", err)
	}

	mu.Lock()
	name := bindingName
	mu.Unlock()
	if name == "" {
		t.Fatal("StartClipboard() did not register a Runtime.addBinding name")
	}

	sendEvent <- map[string]any{
		"method":    "Runtime.bindingCalled",
		"sessionId": "other-session",
		"params":    map[string]any{"name": name, "payload": "background leak"},
	}
	sendEvent <- map[string]any{
		"method":    "Runtime.bindingCalled",
		"sessionId": "sess-1",
		"params":    map[string]any{"name": name, "payload": ""},
	}
	sendEvent <- map[string]any{
		"method":    "Runtime.bindingCalled",
		"sessionId": "sess-1",
		"params":    map[string]any{"name": name, "payload": "focused copy"},
	}

	select {
	case got := <-clipCh:
		if got != "focused copy" {
			t.Fatalf("clipboard event = %q, want %q", got, "focused copy")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for focused clipboard event")
	}

	watchCancel()
	select {
	case _, ok := <-clipCh:
		if ok {
			t.Fatal("expected clipboard channel to close after cancel")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for clipboard channel close")
	}
}

func TestClientStartClipboardRealChromiumCopyPaths(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chromium clipboard copy test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	page := newClipboardTestPage(t)
	client := startRealChromiumClient(t, ctx, page.URL)

	page.waitFor(t, 5*time.Second, func(s clipboardPageSnapshot) bool { return s.ready })
	if err := client.SetViewport(ctx, protocol.ResizeEvent{Width: 520, Height: 360}); err != nil {
		t.Fatalf("SetViewport() error = %v", err)
	}
	page.waitFor(t, 5*time.Second, func(s clipboardPageSnapshot) bool { return s.width == 520 && s.height == 360 })

	clipCh, err := client.StartClipboard(ctx)
	if err != nil {
		t.Fatalf("StartClipboard() error = %v", err)
	}

	clickPoint(t, ctx, client, protocol.MouseEvent{X: 70, Y: 180})
	assertNextClipboard(t, clipCh, "button copy 中文\nline2")

	clickPoint(t, ctx, client, protocol.MouseEvent{X: 220, Y: 180})
	assertNextClipboard(t, clipCh, "execCommand 复制!")

	clickPoint(t, ctx, client, protocol.MouseEvent{X: 70, Y: 230})
	assertNextClipboard(t, clipCh, "custom event 复制 <>")

	clickPoint(t, ctx, client, protocol.MouseEvent{X: 220, Y: 230})
	if err := client.DispatchKey(ctx, protocol.KeyEvent{
		Action: protocol.KeyDown, Key: "c", Code: "KeyC", Modifiers: protocol.ModCtrl,
	}); err != nil {
		t.Fatalf("DispatchKey(Ctrl+C) error = %v", err)
	}
	assertNextClipboard(t, clipCh, "选中的文本 alpha & beta")

	clickPoint(t, ctx, client, protocol.MouseEvent{X: 70, Y: 280})
	if err := client.DispatchKey(ctx, protocol.KeyEvent{
		Action: protocol.KeyDown, Key: "c", Code: "KeyC", Modifiers: protocol.ModCtrl,
	}); err != nil {
		t.Fatalf("DispatchKey(Ctrl+C empty) error = %v", err)
	}
	page.waitFor(t, 5*time.Second, func(s clipboardPageSnapshot) bool { return s.ctrlC >= 2 })

	select {
	case extra := <-clipCh:
		t.Fatalf("unexpected clipboard event for empty-selection Ctrl+C: %q", extra)
	case <-time.After(200 * time.Millisecond):
	}
}

func assertNextClipboard(t *testing.T, ch <-chan string, want string) {
	t.Helper()
	select {
	case got := <-ch:
		if got != want {
			t.Fatalf("clipboard text = %q, want %q", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for clipboard text %q", want)
	}
}

type clipboardPageSnapshot struct {
	ready   bool
	focused bool
	text    string
	ctrlC   int
	width   int
	height  int
}

type clipboardTestPage struct {
	URL     string
	mu      sync.Mutex
	lastSeq int
	cur     clipboardPageSnapshot
}

const clipboardTestHTML = `<!doctype html>
<html>
<body style="margin:0;background:#ffffff;font-family:sans-serif;">
<textarea id="ta" style="position:fixed;left:0;top:0;width:300px;height:100px;"></textarea>
<p id="selectable" style="position:fixed;left:0;top:110px;width:300px;height:40px;margin:0;">选中的文本 alpha &amp; beta</p>
<button id="copy-write" style="position:fixed;left:0;top:160px;width:140px;height:40px;">Copy WriteText</button>
<button id="copy-exec" style="position:fixed;left:150px;top:160px;width:140px;height:40px;">Copy Exec</button>
<button id="copy-custom" style="position:fixed;left:0;top:210px;width:140px;height:40px;">Copy Custom</button>
<button id="select-text" style="position:fixed;left:150px;top:210px;width:140px;height:40px;">Select Text</button>
<button id="clear-sel" style="position:fixed;left:0;top:260px;width:140px;height:40px;">Clear Sel</button>
<script>
const ta = document.getElementById('ta');
let seq = 0;
let focused = false;
let ctrlC = 0;
function report() {
  seq++;
  fetch('/report', {
    method: 'POST',
    headers: {'Content-Type': 'application/x-www-form-urlencoded'},
    body: new URLSearchParams({
      seq: String(seq),
      ready: '1',
      focused: focused ? '1' : '0',
      text: ta.value,
      ctrlc: String(ctrlC),
      w: String(window.innerWidth),
      h: String(window.innerHeight),
    }),
  });
}
ta.addEventListener('focus', () => { focused = true; report(); });
ta.addEventListener('input', report);
window.addEventListener('resize', report);
window.addEventListener('keydown', (e) => {
  if (e.ctrlKey && e.key.toLowerCase() === 'c') {
    ctrlC++;
    report();
  }
});
document.getElementById('copy-write').addEventListener('click', () => {
  navigator.clipboard.writeText('button copy 中文\nline2').catch(() => {});
});
document.getElementById('copy-exec').addEventListener('click', () => {
  const tmp = document.createElement('textarea');
  tmp.value = 'execCommand 复制!';
  document.body.appendChild(tmp);
  tmp.select();
  document.execCommand('copy');
  document.body.removeChild(tmp);
});
let customCopyMode = false;
document.addEventListener('copy', (e) => {
  if (!customCopyMode) return;
  customCopyMode = false;
  e.clipboardData.setData('text/plain', 'custom event 复制 <>');
  e.preventDefault();
});
document.getElementById('copy-custom').addEventListener('click', () => {
  customCopyMode = true;
  document.execCommand('copy');
});
document.getElementById('select-text').addEventListener('click', () => {
  const range = document.createRange();
  range.selectNodeContents(document.getElementById('selectable'));
  const sel = window.getSelection();
  sel.removeAllRanges();
  sel.addRange(range);
});
document.getElementById('clear-sel').addEventListener('click', () => {
  window.getSelection().removeAllRanges();
  ta.blur();
});
window.addEventListener('load', report);
</script>
</body>
</html>`

func newClipboardTestPage(t *testing.T) *clipboardTestPage {
	t.Helper()
	page := &clipboardTestPage{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/report" {
			_ = r.ParseForm()
			var seq, ctrlC, wpx, hpx int
			_, _ = fmt.Sscanf(r.FormValue("seq"), "%d", &seq)
			_, _ = fmt.Sscanf(r.FormValue("ctrlc"), "%d", &ctrlC)
			_, _ = fmt.Sscanf(r.FormValue("w"), "%d", &wpx)
			_, _ = fmt.Sscanf(r.FormValue("h"), "%d", &hpx)
			page.mu.Lock()
			if seq >= page.lastSeq {
				page.lastSeq = seq
				page.cur.ready = r.FormValue("ready") == "1"
				page.cur.focused = r.FormValue("focused") == "1"
				page.cur.text = r.FormValue("text")
				page.cur.ctrlC = ctrlC
				page.cur.width = wpx
				page.cur.height = hpx
			}
			page.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(clipboardTestHTML))
	}))
	t.Cleanup(srv.Close)
	page.URL = srv.URL
	return page
}

func (p *clipboardTestPage) waitReady(t *testing.T, timeout time.Duration) {
	t.Helper()
	p.waitFor(t, timeout, func(s clipboardPageSnapshot) bool { return s.ready })
}

func (p *clipboardTestPage) waitFor(t *testing.T, timeout time.Duration, pred func(clipboardPageSnapshot) bool) {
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
	t.Fatalf("timed out waiting for clipboard page state, last = %+v", snap)
}
