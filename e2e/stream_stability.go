//go:build linux

package e2e

import (
	"fmt"
	"image"
	"image/color"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type animatedScrollPage struct {
	URL string

	mu      sync.Mutex
	scrollY int
}

const animatedScrollHTML = `<!doctype html>
<html>
<head><title>Stream Stability</title></head>
<body style="margin:0;padding:0;background:#101010;height:4000px;">
  <div id="anim" style="position:fixed;left:0;top:0;width:100vw;height:45vh;background:#dc1e1e;z-index:2;"></div>
  <div style="height:400px;background:#202020;"></div>
  <div style="height:400px;background:#e0a010;"></div>
  <div style="height:400px;background:#a020c0;"></div>
  <div style="height:400px;background:#10a0a0;"></div>
  <div style="height:2400px;background:#303030;"></div>
  <script>
    const colors = ['#dc1e1e', '#1ebc3c', '#1e3cdc'];
    const anim = document.getElementById('anim');
    let phase = 0;
    let lastSwitch = performance.now();
    function step(now) {
      if (now - lastSwitch >= 180) {
        phase = (phase + 1) % colors.length;
        anim.style.background = colors[phase];
        lastSwitch = now;
      }
      requestAnimationFrame(step);
    }
    requestAnimationFrame(step);

    let lastSent = -1;
    function reportScroll() {
      const y = Math.round(window.scrollY);
      if (y === lastSent) return;
      lastSent = y;
      fetch('/scroll?y=' + y).catch(() => {});
    }
    window.addEventListener('scroll', reportScroll, { passive: true });
  </script>
</body>
</html>`

func startAnimatedScrollPage(t *testing.T) *animatedScrollPage {
	t.Helper()
	page := &animatedScrollPage{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/scroll" {
			if y, err := strconv.Atoi(r.URL.Query().Get("y")); err == nil {
				page.mu.Lock()
				if y > page.scrollY {
					page.scrollY = y
				}
				page.mu.Unlock()
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(animatedScrollHTML))
	}))
	t.Cleanup(srv.Close)
	page.URL = srv.URL
	return page
}

func (p *animatedScrollPage) MaxScrollY() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.scrollY
}

func writeCountingFFmpegShim(t *testing.T, realFFmpeg string) fakeFFmpegShim {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "counting-ffmpeg-bin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s) error = %v", dir, err)
	}
	logPath := filepath.Join(t.TempDir(), "ffmpeg-count.log")
	script := fmt.Sprintf("#!/bin/sh\necho \"$@\" >> %q\nexec %q \"$@\"\n", logPath, realFFmpeg)
	shimPath := filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(shimPath, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile(%s) error = %v", shimPath, err)
	}
	return fakeFFmpegShim{BinDir: dir, LogPath: logPath}
}

func countEncoderSpawns(logText string) int {
	count := 0
	for line := range strings.SplitSeq(logText, "\n") {
		if strings.Contains(line, "-c:v ") {
			count++
		}
	}
	return count
}

func dominantPrimaryChannel(c color.RGBA) string {
	const minDominant = 130
	const minMargin = 45
	if c.R >= minDominant && int(c.R)-int(max(c.G, c.B)) >= minMargin {
		return "red"
	}
	if c.G >= minDominant && int(c.G)-int(max(c.R, c.B)) >= minMargin {
		return "green"
	}
	if c.B >= minDominant && int(c.B)-int(max(c.R, c.G)) >= minMargin {
		return "blue"
	}
	return ""
}

type animatedSHMExpect struct {
	size      image.Point
	minPhases int
}

func waitForAnimatedSHMPhases(t *testing.T, vt *VirtualKittyTerminal, want animatedSHMExpect) int {
	t.Helper()
	startIdx := len(vt.Frames)
	seen := make(map[string]bool)
	waitForCondition(t, 12*time.Second, func() error {
		if err := vt.Step(); err != nil {
			return err
		}
		for i := startIdx; i < len(vt.Frames); i++ {
			f := vt.Frames[i]
			if f.Medium != "s" || f.Width != want.size.X || f.Height != want.size.Y {
				continue
			}
			px := f.SamplePixel(image.Pt(f.Width/2, f.Height/5))
			if ch := dominantPrimaryChannel(px); ch != "" {
				seen[ch] = true
			}
		}
		if len(seen) >= want.minPhases {
			return nil
		}
		return fmt.Errorf("observed %d/%d animated color phases at %dx%d (seen=%v, frames=%d)",
			len(seen), want.minPhases, want.size.X, want.size.Y, seen, len(vt.Frames)-startIdx)
	})
	return len(vt.Frames) - startIdx
}
