//go:build unix

package e2e

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"
)

type AgentPageState struct {
	TargetClicks int
	InnerWidth   int
	InnerHeight  int
}

type TakeoverTestSite struct {
	BaseURL string
	mu      sync.Mutex
	lastSeq int
	agent   AgentPageState
}

func NewTakeoverTestSite(t *testing.T) *TakeoverTestSite {
	t.Helper()
	site := &TakeoverTestSite{}
	srv := httptest.NewServer(http.HandlerFunc(site.serveHTTP))
	t.Cleanup(srv.Close)
	site.BaseURL = srv.URL
	return site
}

func (s *TakeoverTestSite) AgentSnapshot() AgentPageState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.agent
}

func (s *TakeoverTestSite) WaitForAgent(t *testing.T, timeout time.Duration, pred func(AgentPageState) bool) {
	t.Helper()
	if !waitUntil(timeout, func() bool { return pred(s.AgentSnapshot()) }) {
		t.Fatalf("timed out waiting for Agent Space DOM state, last = %+v", s.AgentSnapshot())
	}
}

func (s *TakeoverTestSite) serveHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/agent-report":
		s.recordAgentReport(r)
		w.WriteHeader(http.StatusNoContent)
	case "/agent":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(takeoverAgentPageHTML))
	case "/ab-app":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(takeoverAgentBrowserHTML))
	default:
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>User Home</title></head><body style="margin:0;background:#20c840;"></body></html>`))
	}
}

func (s *TakeoverTestSite) recordAgentReport(r *http.Request) {
	q := r.URL.Query()
	seq, _ := strconv.Atoi(q.Get("seq"))
	s.mu.Lock()
	defer s.mu.Unlock()
	if seq < s.lastSeq {
		return
	}
	s.lastSeq = seq
	s.agent.TargetClicks, _ = strconv.Atoi(q.Get("clicks"))
	s.agent.InnerWidth, _ = strconv.Atoi(q.Get("w"))
	s.agent.InnerHeight, _ = strconv.Atoi(q.Get("h"))
}

const takeoverAgentPageHTML = `<!doctype html>
<html>
<head><title>Agent Work</title></head>
<body style="margin:0;background:#2040e0;">
<button id="target" style="position:fixed;left:900px;top:40px;width:60px;height:60px;background:#f0d020;border:0;">Hit</button>
<script>
let seq = 0, clicks = 0;
function report() {
  seq++;
  const p = new URLSearchParams({
    seq: String(seq),
    clicks: String(clicks),
    w: String(window.innerWidth),
    h: String(window.innerHeight),
  });
  fetch('/agent-report?' + p.toString());
}
document.getElementById('target').addEventListener('click', () => {
  clicks++;
  report();
});
window.addEventListener('resize', report);
window.addEventListener('load', report);
</script>
</body>
</html>`

const takeoverAgentBrowserHTML = `<!doctype html>
<html>
<head><title>AB Takeover App</title></head>
<body style="margin:0;background:#2040e0;color:#ffffff;">
<button id="inc" onclick="window.__c=(window.__c||0)+1;document.getElementById('count').textContent=String(window.__c);">Increment</button>
<span id="count">0</span>
</body>
</html>`
