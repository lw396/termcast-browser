//go:build linux

package e2e

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type ClipboardState struct {
	Focused     bool
	Text        string
	Selected    bool
	CtrlCCount  int
	InnerWidth  int
	InnerHeight int
}

type ClipboardPage struct {
	URL     string
	mu      sync.Mutex
	lastSeq int
	cur     ClipboardState
}

func NewClipboardPage(t *testing.T) *ClipboardPage {
	t.Helper()
	page := &ClipboardPage{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/report" {
			page.recordReport(r)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(clipboardPageHTML))
	}))
	t.Cleanup(srv.Close)
	page.URL = srv.URL
	return page
}

func (p *ClipboardPage) Snapshot() ClipboardState {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cur
}

func (p *ClipboardPage) WaitFor(t *testing.T, timeout time.Duration, pred func(ClipboardState) bool) {
	t.Helper()
	if !waitUntil(timeout, func() bool { return pred(p.Snapshot()) }) {
		t.Fatalf("timed out waiting for clipboard DOM state, last = %+v", p.Snapshot())
	}
}

func (p *ClipboardPage) recordReport(r *http.Request) {
	_ = r.ParseForm()
	seq, _ := strconv.Atoi(r.FormValue("seq"))
	p.mu.Lock()
	defer p.mu.Unlock()
	if seq < p.lastSeq {
		return
	}
	p.lastSeq = seq
	p.cur.Focused = r.FormValue("focused") == "1"
	p.cur.Text = r.FormValue("text")
	p.cur.Selected = r.FormValue("selected") == "1"
	p.cur.CtrlCCount, _ = strconv.Atoi(r.FormValue("ctrlc"))
	p.cur.InnerWidth, _ = strconv.Atoi(r.FormValue("w"))
	p.cur.InnerHeight, _ = strconv.Atoi(r.FormValue("h"))
}

func ExtractOSC52Payloads(output string) []string {
	const prefix = "\x1b]52;c;"
	var payloads []string
	rest := output
	for {
		_, after, found := strings.Cut(rest, prefix)
		if !found {
			return payloads
		}
		encoded, tail, ok := strings.Cut(after, "\x07")
		if !ok {
			return payloads
		}
		if decoded, err := base64.StdEncoding.DecodeString(encoded); err == nil {
			payloads = append(payloads, string(decoded))
		}
		rest = tail
	}
}

const clipboardPageHTML = `<!doctype html>
<html>
<body style="margin:0;background:#204060;color:#ffffff;font-family:sans-serif;">
<textarea id="ta" style="position:fixed;left:0;top:0;width:400px;height:100px;"></textarea>
<p id="selectable" style="position:fixed;left:0;top:110px;width:400px;height:40px;margin:0;">选中的文本 line &amp; 1</p>
<button id="select-btn" style="position:fixed;left:0;top:160px;width:200px;height:80px;">Select</button>
<button id="copy-btn" style="position:fixed;left:220px;top:160px;width:200px;height:80px;">Copy</button>
<button id="clear-btn" style="position:fixed;left:0;top:240px;width:200px;height:80px;">Clear</button>
<script>
const ta = document.getElementById('ta');
let seq = 0, focused = false, selected = false, ctrlc = 0;
function report() {
  seq++;
  fetch('/report', {
    method: 'POST',
    headers: {'Content-Type': 'application/x-www-form-urlencoded'},
    body: new URLSearchParams({
      seq: String(seq),
      focused: focused ? '1' : '0',
      text: ta.value,
      selected: selected ? '1' : '0',
      ctrlc: String(ctrlc),
      w: String(window.innerWidth),
      h: String(window.innerHeight),
    }),
  });
}
ta.addEventListener('focus', () => { focused = true; report(); });
ta.addEventListener('blur', () => { focused = false; report(); });
ta.addEventListener('input', report);
document.getElementById('select-btn').addEventListener('click', () => {
  const range = document.createRange();
  range.selectNodeContents(document.getElementById('selectable'));
  const sel = window.getSelection();
  sel.removeAllRanges();
  sel.addRange(range);
  selected = true;
  report();
});
document.getElementById('copy-btn').addEventListener('click', () => {
  navigator.clipboard.writeText('按钮复制\nhello <>').catch(() => {});
});
document.getElementById('clear-btn').addEventListener('click', () => {
  window.getSelection().removeAllRanges();
  ta.blur();
  selected = false;
  report();
});
window.addEventListener('keydown', (e) => {
  if (e.ctrlKey && e.key.toLowerCase() === 'c') {
    ctrlc++;
    report();
  }
});
window.addEventListener('resize', report);
window.addEventListener('load', report);
</script>
</body>
</html>`
