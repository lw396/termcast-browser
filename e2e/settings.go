//go:build linux

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/lw396/termcast-browser/internal/config"
)

type SettingsPageState struct {
	Path        string
	InnerWidth  int
	InnerHeight int
	DPR         float64
	Clicks      int
}

type SettingsTestSite struct {
	BaseURL string
	mu      sync.Mutex
	seq     int
	state   SettingsPageState
}

const settingsPrimaryHTML = `<!doctype html>
<html>
<head><title>Settings Primary</title></head>
<body style="margin:0;width:100vw;height:100vh;overflow:hidden;background:#e02020;cursor:pointer;">
<div id="pulse" style="position:fixed;left:4px;top:4px;width:12px;height:12px;background:#ffffff;"></div>
<script>
let seq = 0, clicks = 0, tick = 0;
function report() {
  seq++;
  const p = new URLSearchParams({
    seq: String(seq),
    path: '/page1',
    w: String(window.innerWidth),
    h: String(window.innerHeight),
    dpr: String(window.devicePixelRatio),
    clicks: String(clicks),
  });
  fetch('/report?' + p.toString());
}
document.addEventListener('click', () => { clicks++; report(); });
window.addEventListener('resize', report);
window.addEventListener('load', report);
setInterval(() => {
  tick++;
  document.getElementById('pulse').style.opacity = (tick % 2 === 0) ? '1' : '0.4';
  report();
}, 150);
</script>
</body>
</html>`

const settingsSecondaryHTML = `<!doctype html>
<html>
<head><title>Settings Secondary</title></head>
<body style="margin:0;width:100vw;height:100vh;overflow:hidden;background:#20c840;">
<div id="pulse" style="position:fixed;left:4px;top:4px;width:12px;height:12px;background:#ffffff;"></div>
<script>
let seq = 0, tick = 0;
function report() {
  seq++;
  const p = new URLSearchParams({
    seq: String(seq),
    path: '/page2',
    w: String(window.innerWidth),
    h: String(window.innerHeight),
    dpr: String(window.devicePixelRatio),
    clicks: '0',
  });
  fetch('/report?' + p.toString());
}
window.addEventListener('resize', report);
window.addEventListener('load', report);
setInterval(() => {
  tick++;
  document.getElementById('pulse').style.opacity = (tick % 2 === 0) ? '1' : '0.4';
  report();
}, 150);
</script>
</body>
</html>`

func NewSettingsTestSite(t *testing.T) *SettingsTestSite {
	t.Helper()
	site := &SettingsTestSite{}
	srv := httptest.NewServer(http.HandlerFunc(site.serveHTTP))
	t.Cleanup(srv.Close)
	site.BaseURL = srv.URL
	return site
}

func (s *SettingsTestSite) serveHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/report":
		s.handleReport(w, r)
	case "/page2":
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(settingsSecondaryHTML))
	default:
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(settingsPrimaryHTML))
	}
}

func (s *SettingsTestSite) handleReport(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	seq, _ := strconv.Atoi(q.Get("seq"))
	path := q.Get("path")

	s.mu.Lock()
	if path != s.state.Path || seq >= s.seq {
		s.seq = seq
		s.state.Path = path
		s.state.InnerWidth, _ = strconv.Atoi(q.Get("w"))
		s.state.InnerHeight, _ = strconv.Atoi(q.Get("h"))
		s.state.DPR, _ = strconv.ParseFloat(q.Get("dpr"), 64)
		if path == "/page1" {
			s.state.Clicks, _ = strconv.Atoi(q.Get("clicks"))
		}
	}
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (s *SettingsTestSite) Snapshot() SettingsPageState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

func (s *SettingsTestSite) WaitFor(t *testing.T, timeout time.Duration, pred func(SettingsPageState) bool) {
	t.Helper()
	if waitUntil(timeout, func() bool { return pred(s.Snapshot()) }) {
		return
	}
	t.Fatalf("timed out waiting for settings page state, last = %+v", s.Snapshot())
}

type LocalAttachPTYOptions struct {
	Size      pty.Winsize
	ExtraArgs []string
}

func StartLocalAttachPTY(ctx context.Context, h *Harness, opts LocalAttachPTYOptions) (*PTYProcess, error) {
	args := []string{
		"attach",
		"--socket", h.SocketPath,
	}
	args = append(args, opts.ExtraArgs...)

	env := replaceEnvVars(h.Env(), map[string]string{
		"XDG_CONFIG_HOME": filepath.Join(h.TempDir, "xdg-config"),
		"TERMCAST_CONFIG": "",
	})
	return StartPTY(ctx, PTYConfig{
		Command: h.BinaryPath,
		Args:    args,
		Env:     env,
		Size:    opts.Size,
	})
}

type ptyOutputExpect struct {
	viewer *PTYProcess
	offset int
	wants  []string
}

func waitForPTYOutputAfter(t *testing.T, expect ptyOutputExpect) string {
	t.Helper()
	var matched string
	waitForCondition(t, 12*time.Second, func() error {
		out := expect.viewer.Output()
		if len(out) < expect.offset {
			return fmt.Errorf("output len %d < offset %d", len(out), expect.offset)
		}
		tail := out[expect.offset:]
		for _, want := range expect.wants {
			if !strings.Contains(tail, want) {
				return fmt.Errorf("PTY output after offset %d missing %q (tail %d bytes)", expect.offset, want, len(tail))
			}
		}
		matched = tail
		return nil
	})
	return matched
}

func loadSettingsConfig(t *testing.T, path string) config.ViewerConfig {
	t.Helper()
	cfg, warnings := config.Load(path)
	if len(warnings) > 0 {
		t.Fatalf("config.Load(%s) warnings = %v", path, warnings)
	}
	return cfg
}
