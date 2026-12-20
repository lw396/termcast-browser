//go:build linux

package e2e

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

type PTYTermios struct {
	Lflag uint32
}

func (t PTYTermios) IsRaw() bool {
	return t.Lflag&(unix.ICANON|unix.ECHO|unix.ISIG) == 0
}

func (t PTYTermios) IsCanonicalEcho() bool {
	return t.Lflag&unix.ICANON != 0 && t.Lflag&unix.ECHO != 0
}

func ReadPTYTermios(proc *PTYProcess) (PTYTermios, error) {
	if proc == nil || proc.file == nil {
		return PTYTermios{}, fmt.Errorf("e2e: pty process has no file")
	}
	ios, err := unix.IoctlGetTermios(int(proc.file.Fd()), unix.TCGETS)
	if err != nil {
		return PTYTermios{}, fmt.Errorf("e2e: read pty termios: %w", err)
	}
	return PTYTermios{Lflag: ios.Lflag}, nil
}

func HasLiveChildProcess(parentPID int) bool {
	if parentPID <= 0 {
		return false
	}
	out, err := exec.Command("ps", "-eo", "ppid=,pid=").Output()
	if err != nil {
		return false
	}
	want := strconv.Itoa(parentPID)
	for line := range strings.SplitSeq(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == want {
			return true
		}
	}
	return false
}

type InteractionState struct {
	Clicks        int
	Text          string
	CtrlC         bool
	Escaped       bool
	CtrlBackslash bool
	InnerWidth    int
	InnerHeight   int
}

type InteractionPage struct {
	URL     string
	mu      sync.Mutex
	lastSeq int
	cur     InteractionState
}

func NewInteractionPage(t *testing.T) *InteractionPage {
	t.Helper()
	page := &InteractionPage{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/report" {
			page.recordReport(r)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(interactionPageHTML))
	}))
	t.Cleanup(srv.Close)
	page.URL = srv.URL
	return page
}

func (p *InteractionPage) Snapshot() InteractionState {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cur
}

func (p *InteractionPage) WaitFor(t *testing.T, timeout time.Duration, pred func(InteractionState) bool) {
	t.Helper()
	if !waitUntil(timeout, func() bool { return pred(p.Snapshot()) }) {
		t.Fatalf("timed out waiting for interaction DOM state, last = %+v", p.Snapshot())
	}
}

func (p *InteractionPage) recordReport(r *http.Request) {
	q := r.URL.Query()
	seq, _ := strconv.Atoi(q.Get("seq"))
	p.mu.Lock()
	defer p.mu.Unlock()
	if seq < p.lastSeq {
		return
	}
	p.lastSeq = seq
	p.cur.Clicks, _ = strconv.Atoi(q.Get("clicks"))
	p.cur.Text = q.Get("text")
	p.cur.CtrlC = q.Get("ctrlc") == "1"
	p.cur.Escaped = q.Get("esc") == "1"
	p.cur.CtrlBackslash = q.Get("ctrlbs") == "1"
	p.cur.InnerWidth, _ = strconv.Atoi(q.Get("w"))
	p.cur.InnerHeight, _ = strconv.Atoi(q.Get("h"))
}

const interactionPageHTML = `<!doctype html>
<html>
<body style="margin:0;background:#184890;">
<button id="btn" style="position:fixed;left:0;top:0;width:300px;height:180px;">Click</button>
<input id="box" style="position:fixed;left:0;top:200px;width:300px;height:40px;" />
<script>
let seq = 0, clicks = 0, ctrlc = 0, esc = 0, ctrlbs = 0;
const box = document.getElementById('box');
function report() {
  seq++;
  const p = new URLSearchParams({
    seq: String(seq),
    clicks: String(clicks),
    text: box.value,
    ctrlc: String(ctrlc),
    esc: String(esc),
    ctrlbs: String(ctrlbs),
    w: String(window.innerWidth),
    h: String(window.innerHeight),
  });
  fetch('/report?' + p.toString());
}
document.getElementById('btn').addEventListener('click', () => {
  clicks++;
  box.focus();
  report();
});
box.addEventListener('input', report);
window.addEventListener('keydown', (e) => {
  if (e.ctrlKey && e.key.toLowerCase() === 'c') { ctrlc = 1; report(); }
  if (e.key === 'Escape') { esc = 1; report(); }
  if (e.ctrlKey && e.key === '\\') { ctrlbs = 1; report(); }
});
window.addEventListener('resize', report);
window.addEventListener('load', report);
</script>
</body>
</html>`
