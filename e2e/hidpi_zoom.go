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

type HiDPIUserState struct {
	InnerWidth   int
	InnerHeight  int
	DPR          float64
	TargetClicks int
	LastClickX   float64
	LastClickY   float64
	WheelCount   int
	LastWheelX   float64
	LastWheelY   float64
	LastDeltaY   float64
}

type HiDPIZoomSite struct {
	BaseURL string
	mu      sync.Mutex
	userSeq int
	user    HiDPIUserState
	agent   AgentPageState
}

const hidpiUserHTML = `<!doctype html>
<html>
<head><title>HiDPI User</title></head>
<body style="margin:0;background:#103060;height:2000px;">
<button id="target" style="position:fixed;left:200px;top:100px;width:60px;height:40px;background:#20c060;border:0;">Hit</button>
<div id="pulse" style="position:fixed;left:4px;top:4px;width:12px;height:12px;background:#ffffff;"></div>
<script>
let seq = 0, targetClicks = 0, lastClickX = 0, lastClickY = 0;
let wheelCount = 0, lastWheelX = 0, lastWheelY = 0, lastDeltaY = 0, tick = 0;
function report() {
  seq++;
  const p = new URLSearchParams({
    seq: String(seq),
    w: String(window.innerWidth),
    h: String(window.innerHeight),
    dpr: String(window.devicePixelRatio),
    clicks: String(targetClicks),
    cx: String(lastClickX),
    cy: String(lastClickY),
    wheels: String(wheelCount),
    wx: String(lastWheelX),
    wy: String(lastWheelY),
    dy: String(lastDeltaY),
  });
  fetch('/user-report?' + p.toString());
}
document.getElementById('target').addEventListener('click', (e) => {
  targetClicks++;
  lastClickX = e.clientX;
  lastClickY = e.clientY;
  report();
});
window.addEventListener('wheel', (e) => {
  wheelCount++;
  lastWheelX = e.clientX;
  lastWheelY = e.clientY;
  lastDeltaY = e.deltaY;
  report();
});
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

const hidpiAgentHTML = `<!doctype html>
<html>
<head><title>Agent Space Target</title></head>
<body style="margin:0;background:#2040e0;">
<button id="agent-target" style="position:fixed;left:860px;top:40px;width:160px;height:120px;background:#e02020;border:0;">Agent Target</button>
<button id="inc" style="position:fixed;left:20px;top:20px;width:120px;height:40px;" onclick="window.__c=(window.__c||0)+1;document.getElementById('count').textContent=String(window.__c);">Click Me</button>
<span id="count">0</span>
<script>
let targetClicks = 0;
function report() {
  const p = new URLSearchParams({
    w: String(window.innerWidth),
    h: String(window.innerHeight),
    clicks: String(targetClicks),
  });
  fetch('/agent-report?' + p.toString());
}
document.getElementById('agent-target').addEventListener('click', () => {
  targetClicks++;
  report();
});
window.addEventListener('resize', report);
window.addEventListener('load', report);
setInterval(report, 200);
</script>
</body>
</html>`

func NewHiDPIZoomSite(t *testing.T) *HiDPIZoomSite {
	t.Helper()
	site := &HiDPIZoomSite{}
	srv := httptest.NewServer(http.HandlerFunc(site.serveHTTP))
	t.Cleanup(srv.Close)
	site.BaseURL = srv.URL
	return site
}

func (s *HiDPIZoomSite) serveHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/user-report":
		s.handleUserReport(w, r)
	case "/agent-report":
		s.handleAgentReport(w, r)
	case "/agent":
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(hidpiAgentHTML))
	default:
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(hidpiUserHTML))
	}
}

func (s *HiDPIZoomSite) handleUserReport(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	seq, _ := strconv.Atoi(q.Get("seq"))
	s.mu.Lock()
	if seq >= s.userSeq {
		s.userSeq = seq
		s.user.InnerWidth, _ = strconv.Atoi(q.Get("w"))
		s.user.InnerHeight, _ = strconv.Atoi(q.Get("h"))
		s.user.DPR, _ = strconv.ParseFloat(q.Get("dpr"), 64)
		s.user.TargetClicks, _ = strconv.Atoi(q.Get("clicks"))
		s.user.LastClickX, _ = strconv.ParseFloat(q.Get("cx"), 64)
		s.user.LastClickY, _ = strconv.ParseFloat(q.Get("cy"), 64)
		s.user.WheelCount, _ = strconv.Atoi(q.Get("wheels"))
		s.user.LastWheelX, _ = strconv.ParseFloat(q.Get("wx"), 64)
		s.user.LastWheelY, _ = strconv.ParseFloat(q.Get("wy"), 64)
		s.user.LastDeltaY, _ = strconv.ParseFloat(q.Get("dy"), 64)
	}
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (s *HiDPIZoomSite) handleAgentReport(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	s.mu.Lock()
	s.agent.InnerWidth, _ = strconv.Atoi(q.Get("w"))
	s.agent.InnerHeight, _ = strconv.Atoi(q.Get("h"))
	s.agent.TargetClicks, _ = strconv.Atoi(q.Get("clicks"))
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (s *HiDPIZoomSite) UserSnapshot() HiDPIUserState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.user
}

func (s *HiDPIZoomSite) AgentSnapshot() AgentPageState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.agent
}

func (s *HiDPIZoomSite) WaitForUser(t *testing.T, timeout time.Duration, pred func(HiDPIUserState) bool) {
	t.Helper()
	if waitUntil(timeout, func() bool { return pred(s.UserSnapshot()) }) {
		return
	}
	t.Fatalf("timed out waiting for HiDPI user page state, last = %+v", s.UserSnapshot())
}

func (s *HiDPIZoomSite) WaitForAgent(t *testing.T, timeout time.Duration, pred func(AgentPageState) bool) {
	t.Helper()
	if waitUntil(timeout, func() bool { return pred(s.AgentSnapshot()) }) {
		return
	}
	t.Fatalf("timed out waiting for HiDPI agent page state, last = %+v", s.AgentSnapshot())
}
