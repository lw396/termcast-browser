//go:build linux

package e2e

import (
	"fmt"
	"image"
	"image/color"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const adaptiveQualityPageHTML = `<!doctype html>
<html>
<head>
<title>Adaptive Quality E2E</title>
<style>
  * { box-sizing: border-box; }
  html, body {
    margin: 0;
    padding: 0;
    width: 640px;
    height: 440px;
    overflow: hidden;
    background: #10141c;
    font-family: monospace;
  }
  #sel-text::selection {
    background: #2060ff;
    color: #ffffff;
  }
</style>
</head>
<body>
  <div style="position:fixed;left:0;top:0;width:320px;height:180px;background:#10141c;padding:10px;font:13px/18px monospace;">
    <div style="color:#ff2a55;">const mode = "auto:ultra";</div>
    <div style="color:#00e5ff;">fn chroma(px: RGBA) -&gt; 444 {}</div>
    <div style="color:#ffd166;">// sharp colored text</div>
    <canvas id="chroma-stripes" width="64" height="64" style="position:fixed;left:20px;top:96px;width:64px;height:64px;image-rendering:pixelated;"></canvas>
  </div>
  <div style="position:fixed;left:320px;top:0;width:320px;height:180px;background:#121620;">
    <div id="sel-text" style="position:fixed;left:336px;top:20px;width:288px;height:140px;font:bold 20px/32px monospace;color:#f0f4ff;user-select:text;white-space:pre;">SELECTABLE CRISP
BLUE HIGHLIGHT
TEXT BLOCK 0123</div>
  </div>
  <div id="scroller" style="position:fixed;left:0;top:180px;width:640px;height:260px;overflow-y:scroll;background:#1b4d3e;">
    <div style="height:260px;background:#1b4d3e;color:#e0ffe8;padding:14px;font:bold 16px monospace;">BAND ONE INITIAL</div>
    <div style="height:800px;background:#8c2d8c;color:#ffe8ff;padding:14px;font:bold 16px monospace;">BAND TWO SCROLLED</div>
    <div style="height:600px;background:#b86b14;color:#fff6e0;padding:14px;font:bold 16px monospace;">BAND THREE DEEP</div>
  </div>
  <canvas id="motion-box" width="600" height="240" style="position:fixed;left:0;top:180px;width:600px;height:240px;display:none;"></canvas>
  <div id="pulse" style="position:fixed;right:4px;bottom:4px;width:14px;height:14px;background:#ffffff;z-index:10;"></div>
  <script>
    const stripes = document.getElementById('chroma-stripes').getContext('2d');
    for (let x = 0; x < 64; x++) {
      stripes.fillStyle = (x % 2 === 0) ? '#ff2040' : '#00e5ff';
      stripes.fillRect(x, 0, 1, 64);
    }

    const scroller = document.getElementById('scroller');
    const motionCanvas = document.getElementById('motion-box');
    const motionCtx = motionCanvas.getContext('2d');
    const pulse = document.getElementById('pulse');

    let seq = 0;
    let motionOn = false;
    let motionTick = 0;
    let pulseTick = 0;

    function report() {
      seq++;
      const sel = String(window.getSelection ? window.getSelection() : '').trim();
      const params = new URLSearchParams({
        seq: String(seq),
        selLen: String(sel.length),
        scrollY: String(Math.round(scroller.scrollTop)),
        motion: motionOn ? '1' : '0',
      });
      fetch('/report?' + params.toString()).catch(() => {});
    }

    document.addEventListener('selectionchange', report);
    scroller.addEventListener('scroll', report, { passive: true });
    window.addEventListener('keydown', (e) => {
      if (e.key === 'm' || e.key === 'M') {
        motionOn = !motionOn;
        motionCanvas.style.display = motionOn ? 'block' : 'none';
        report();
      }
    });
    window.addEventListener('load', report);

    setInterval(() => {
      pulseTick++;
      pulse.style.background = (pulseTick % 2 === 0) ? '#ffffff' : '#20d080';
    }, 160);

    setInterval(() => {
      if (!motionOn) return;
      motionTick++;
      const colors = ['#e6194b', '#3cb44b', '#4363d8', '#f58231', '#00d8ff', '#ffe119'];
      for (let y = 0; y < 240; y += 16) {
        for (let x = 0; x < 600; x += 20) {
          motionCtx.fillStyle = colors[(x / 20 + y / 16 + motionTick) % colors.length];
          motionCtx.fillRect(x, y, 20, 16);
        }
      }
    }, 55);
  </script>
</body>
</html>`

var (
	adaptiveNetworkRe = regexp.MustCompile(`Network\s+(fast|normal|congested)\s+·\s+rtt\s+([0-9]+(?:\.[0-9]+)?)ms(?:\s+\(min\s+([0-9]+(?:\.[0-9]+)?)ms\))?\s+·\s+([0-9]+(?:\.[0-9]+)?)\s+(kbps|Mbps)`)
	adaptiveBitrateRe = regexp.MustCompile(`Bitrate\s+([0-9]+)\s+kbps(?:\s+\((low|balanced|high|ultra)\))?`)
	adaptiveCaptureRe = regexp.MustCompile(`Capture\s+(png|jpeg)\s+·\s+([0-9]+)fps`)
)

type AdaptivePageState struct {
	SelectedLen int
	ScrollY     int
	MotionOn    bool
}

type AdaptiveQualitySite struct {
	URL     string
	mu      sync.Mutex
	lastSeq int
	state   AdaptivePageState
}

func startAdaptiveQualityTestSite(t *testing.T) *AdaptiveQualitySite {
	t.Helper()
	site := &AdaptiveQualitySite{}
	srv := httptest.NewServer(http.HandlerFunc(site.serveHTTP))
	t.Cleanup(srv.Close)
	site.URL = srv.URL
	return site
}

func (s *AdaptiveQualitySite) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/report" {
		s.handleReport(r)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(adaptiveQualityPageHTML))
}

func (s *AdaptiveQualitySite) handleReport(r *http.Request) {
	q := r.URL.Query()
	seq, _ := strconv.Atoi(q.Get("seq"))
	s.mu.Lock()
	defer s.mu.Unlock()
	if seq < s.lastSeq {
		return
	}
	s.lastSeq = seq
	s.state.SelectedLen, _ = strconv.Atoi(q.Get("selLen"))
	s.state.ScrollY, _ = strconv.Atoi(q.Get("scrollY"))
	s.state.MotionOn = q.Get("motion") == "1"
}

func (s *AdaptiveQualitySite) Snapshot() AdaptivePageState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

func (s *AdaptiveQualitySite) WaitFor(t *testing.T, timeout time.Duration, pred func(AdaptivePageState) bool) {
	t.Helper()
	if waitUntil(timeout, func() bool { return pred(s.Snapshot()) }) {
		return
	}
	t.Fatalf("timed out waiting for adaptive page state, last = %+v", s.Snapshot())
}

type ParsedAdaptiveDiag struct {
	LinkState     string
	RTTMs         float64
	MinRTTMs      float64
	EstimatedKbps float64
	BitrateKbps   int
	AdaptiveTier  string
	CaptureFormat string
	TargetFPS     int
	RawPlain      string
}

type adaptiveDiagExpect struct {
	viewer  *PTYProcess
	offset  int
	timeout time.Duration
	label   string
	match   func(ParsedAdaptiveDiag) bool
}

func waitForAdaptiveModalDiag(t *testing.T, want adaptiveDiagExpect) ParsedAdaptiveDiag {
	t.Helper()
	timeout := want.timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	var matched ParsedAdaptiveDiag
	var last ParsedAdaptiveDiag
	var lastErr error
	waitForCondition(t, timeout, func() error {
		out := want.viewer.Output()
		if len(out) < want.offset {
			return fmt.Errorf("output len %d < offset %d", len(out), want.offset)
		}
		plain := stripDiagnosticsANSI(out[want.offset:])
		parsed, err := parseAdaptiveModalDiag(plain)
		if err != nil {
			lastErr = err
			return fmt.Errorf("waiting for %s: %w", want.label, err)
		}
		last = parsed
		if want.match(parsed) {
			matched = parsed
			return nil
		}
		return fmt.Errorf("waiting for %s: got link=%q rtt=%.1fms minRTT=%.1fms bwe=%.0fkbps bitrate=%dkbps tier=%q capture=%s@%dfps (parseErr=%v)",
			want.label, last.LinkState, last.RTTMs, last.MinRTTMs, last.EstimatedKbps, last.BitrateKbps, last.AdaptiveTier, last.CaptureFormat, last.TargetFPS, lastErr)
	})
	return matched
}

func parseAdaptiveModalDiag(plain string) (ParsedAdaptiveDiag, error) {
	netMatch, err := lastRegexMatch(adaptiveNetworkRe, plain, "Network diagnostics row")
	if err != nil {
		return ParsedAdaptiveDiag{}, err
	}
	brMatch, err := lastRegexMatch(adaptiveBitrateRe, plain, "Bitrate/tier row")
	if err != nil {
		return ParsedAdaptiveDiag{}, err
	}

	bweVal := mustParseFloat(netMatch[4])
	if netMatch[5] == "Mbps" {
		bweVal *= 1000.0
	}
	parsed := ParsedAdaptiveDiag{
		LinkState:     netMatch[1],
		RTTMs:         mustParseFloat(netMatch[2]),
		MinRTTMs:      mustParseFloat(netMatch[3]),
		EstimatedKbps: bweVal,
		BitrateKbps:   mustParseInt(brMatch[1]),
		AdaptiveTier:  brMatch[2],
		RawPlain:      plain,
	}
	if capMatch, err := lastRegexMatch(adaptiveCaptureRe, plain, "Capture diagnostics"); err == nil {
		parsed.CaptureFormat = capMatch[1]
		parsed.TargetFPS = mustParseInt(capMatch[2])
	}
	return parsed, nil
}

func hasCrispRedCyanChromaStripes(f CapturedKittyFrame) bool {
	if f.Width != 640 || f.Height != 440 {
		return false
	}
	crispEven := 0
	crispOdd := 0
	for dx := range 64 {
		px := f.SamplePixel(image.Pt(20+dx, 128))
		if dx%2 == 0 {
			if px.R >= 200 && int(px.R)-int(px.B) >= 120 {
				crispEven++
			}
			continue
		}
		if px.B >= 200 && px.G >= 170 && int(px.B)-int(px.R) >= 120 {
			crispOdd++
		}
	}
	return crispEven >= 28 && crispOdd >= 28
}

func hasCrispBlueTextSelection(f CapturedKittyFrame) bool {
	if f.Width != 640 || f.Height != 440 {
		return false
	}
	blueCount := 0
	whiteCount := 0
	for y := 24; y < 80; y += 2 {
		for x := 342; x < 560; x += 2 {
			px := f.SamplePixel(image.Pt(x, y))
			if px.B >= 200 && px.R <= 85 && px.G <= 135 {
				blueCount++
			} else if px.R >= 200 && px.G >= 200 && px.B >= 200 {
				whiteCount++
			}
		}
	}
	return blueCount >= 200 && whiteCount >= 40
}

func isScrolledMagentaBand(px color.RGBA) bool {
	return px.R >= 100 && px.B >= 100 && int(px.R)-int(px.G) >= 45 && int(px.B)-int(px.G) >= 45
}

func dragSelectAdaptiveText(t *testing.T, viewer *PTYProcess) {
	t.Helper()
	seq := strings.Join([]string{
		"\x1b[<0;43;4M",
		"\x1b[<32;52;4M",
		"\x1b[<32;62;4M",
		"\x1b[<32;74;4M",
		"\x1b[<32;74;5M",
		"\x1b[<0;74;5m",
	}, "")
	if _, err := viewer.Write([]byte(seq)); err != nil {
		t.Fatalf("write drag-select SGR sequence: %v", err)
	}
}

func sendSGRWheelDown(t *testing.T, viewer *PTYProcess, count int) {
	t.Helper()
	var b strings.Builder
	for range count {
		b.WriteString("\x1b[<65;40;16M")
	}
	if _, err := viewer.Write([]byte(b.String())); err != nil {
		t.Fatalf("write SGR wheel sequence: %v", err)
	}
}

func waitForNewSHMFrames(t *testing.T, vt *VirtualKittyTerminal, minNew int) int {
	t.Helper()
	start := countSHMFrames(vt)
	waitForCondition(t, 12*time.Second, func() error {
		if err := vt.Step(); err != nil {
			return err
		}
		got := countSHMFrames(vt) - start
		if got >= minNew {
			return nil
		}
		return fmt.Errorf("received %d/%d new SHM frames", got, minNew)
	})
	return countSHMFrames(vt) - start
}

func countSHMFrames(vt *VirtualKittyTerminal) int {
	n := 0
	for _, f := range vt.Frames {
		if f.Medium == "s" {
			n++
		}
	}
	return n
}

const hotspotLatencyPageHTML = `<!doctype html>
<html>
<head>
<title>Hotspot Latency E2E</title>
<style>
  html, body { margin: 0; padding: 0; width: 100vw; height: 100vh; overflow: hidden; }
  canvas { display: block; width: 100vw; height: 100vh; }
</style>
</head>
<body>
<canvas id="c" width="1600" height="1000"></canvas>
<script>
  const c = document.getElementById('c');
  const ctx = c.getContext('2d');
  const palettes = [['#d92626', '#202020'], ['#1fa84a', '#181818'], ['#2668e6', '#101010']];
  let step = 0, scrollTick = 0;
  function draw(seed) {
    const [bg, fg] = palettes[step % palettes.length];
    ctx.fillStyle = bg;
    ctx.fillRect(0, 0, c.width, c.height);
    ctx.fillStyle = fg;
    ctx.font = 'bold 18px monospace';
    for (let y = 24; y < c.height; y += 22) {
      let line = '';
      for (let x = 0; x < 90; x++) {
        line += String.fromCharCode(33 + ((x * 13 + y * 7 + seed * 31 + step * 17) % 90));
      }
      ctx.fillText(line, 12, y);
    }
    ctx.fillStyle = bg;
    ctx.fillRect(0, 0, 120, 120);
  }
  draw(0);
  window.addEventListener('keydown', (e) => {
    if (e.key === 'n' || e.key === 'N') {
      step++;
      draw(scrollTick);
      fetch('/step?step=' + step).catch(() => {});
    }
  });
  window.addEventListener('wheel', () => { scrollTick++; draw(scrollTick); }, { passive: true });
</script>
</body>
</html>`

func matchSolidCornerColor(want color.RGBA) func(CapturedKittyFrame) bool {
	return func(f CapturedKittyFrame) bool {
		px := f.SamplePixel(image.Pt(40, 40))
		return channelClose(px.R, want.R, 45) && channelClose(px.G, want.G, 45) && channelClose(px.B, want.B, 45)
	}
}

func channelClose(a, b, tol uint8) bool {
	if a > b {
		return a-b <= tol
	}
	return b-a <= tol
}
