//go:build linux

package e2e

import (
	"fmt"
	"image"
	"image/color"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

var (
	losslessRed    = color.RGBA{R: 230, G: 25, B: 75, A: 255}
	losslessGreen  = color.RGBA{R: 60, G: 180, B: 75, A: 255}
	losslessBlue   = color.RGBA{R: 67, G: 99, B: 216, A: 255}
	losslessOrange = color.RGBA{R: 245, G: 130, B: 49, A: 255}
	losslessPurple = color.RGBA{R: 145, G: 30, B: 180, A: 255}
	losslessTeal   = color.RGBA{R: 0, G: 128, B: 128, A: 255}
	losslessBlack  = color.RGBA{R: 0, G: 0, B: 0, A: 255}
	losslessWhite  = color.RGBA{R: 255, G: 255, B: 255, A: 255}
)

const idleLosslessPage1HTML = `<!doctype html>
<html>
<head><title>Lossless Page 1</title></head>
<body style="margin:0;padding:0;overflow:hidden;position:relative;width:100vw;height:100vh;background:#ffffff;">
  <div style="position:fixed;left:0;top:0;width:50%;height:50%;background:#e6194b;"></div>
  <div style="position:fixed;left:50%;top:0;width:50%;height:50%;background:#3cb44b;"></div>
  <div style="position:fixed;left:0;top:50%;width:50%;height:50%;background:#ffffff;color:#000000;font:12px/14px monospace;padding:6px;box-sizing:border-box;">
    <div>Cr1sp 12px monospace text: 0O1lI {}[]</div>
    <div>Exact chroma &amp; lossless idle clarity</div>
  </div>
  <canvas id="stripes" width="64" height="64" style="position:fixed;left:40px;top:300px;width:64px;height:64px;image-rendering:pixelated;"></canvas>
  <div style="position:fixed;left:50%;top:50%;width:50%;height:50%;background:#4363d8;"></div>
  <div id="pulse" style="position:fixed;right:4px;bottom:4px;width:8px;height:8px;background:#000000;"></div>
  <script>
    const c = document.getElementById('stripes');
    const ctx = c.getContext('2d');
    for (let x = 0; x < 64; x++) {
      ctx.fillStyle = (x % 2 === 0) ? '#000000' : '#ffffff';
      ctx.fillRect(x, 0, 1, 64);
    }
    let ticks = 0;
    const pulse = document.getElementById('pulse');
    function tick() {
      ticks++;
      pulse.style.background = (ticks % 2 === 0) ? '#ffffff' : '#000000';
      if (ticks < 4) requestAnimationFrame(tick);
    }
    requestAnimationFrame(tick);
  </script>
</body>
</html>`

const idleLosslessPage2HTML = `<!doctype html>
<html>
<head><title>Lossless Page 2</title></head>
<body style="margin:0;padding:0;overflow:hidden;position:relative;width:100vw;height:100vh;">
  <div style="position:fixed;left:0;top:0;width:50%;height:100%;background:#f58231;"></div>
  <div style="position:fixed;left:50%;top:0;width:50%;height:100%;background:#911eb4;"></div>
</body>
</html>`

const idleLosslessPage3HTML = `<!doctype html>
<html>
<head><title>Lossless Tab 2</title></head>
<body style="margin:0;padding:0;overflow:hidden;width:100vw;height:100vh;background:#008080;"></body>
</html>`

func startIdleLosslessTestSite(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/page2":
			_, _ = w.Write([]byte(idleLosslessPage2HTML))
		case "/page3":
			_, _ = w.Write([]byte(idleLosslessPage3HTML))
		default:
			_, _ = w.Write([]byte(idleLosslessPage1HTML))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

type losslessSHMExpect struct {
	label string
	match func(CapturedKittyFrame) bool
}

func waitForSHMFrameMatching(t *testing.T, vt *VirtualKittyTerminal, want losslessSHMExpect) CapturedKittyFrame {
	t.Helper()
	var matched CapturedKittyFrame
	var last CapturedKittyFrame
	waitForCondition(t, 12*time.Second, func() error {
		if err := vt.Step(); err != nil {
			return err
		}
		for i := len(vt.Frames) - 1; i >= 0; i-- {
			f := vt.Frames[i]
			if f.Medium != "s" {
				continue
			}
			last = f
			if want.match(f) {
				matched = f
				return nil
			}
			break
		}
		return fmt.Errorf("latest SHM frame (%dx%d, total=%d) does not satisfy %s (topLeft=%v topRight=%v botRight=%v)",
			last.Width, last.Height, len(vt.Frames), want.label,
			last.SamplePixel(image.Pt(last.Width/4, last.Height/4)),
			last.SamplePixel(image.Pt((last.Width*3)/4, last.Height/4)),
			last.SamplePixel(image.Pt((last.Width*3)/4, (last.Height*3)/4)),
		)
	})
	return matched
}

func matchesLosslessPage1SHM(f CapturedKittyFrame) bool {
	if f.Width != 640 || f.Height != 440 {
		return false
	}
	if f.SamplePixel(image.Pt(160, 110)) != losslessRed ||
		f.SamplePixel(image.Pt(480, 110)) != losslessGreen ||
		f.SamplePixel(image.Pt(480, 330)) != losslessBlue {
		return false
	}
	// Verify crisp 1px alternating black/white vertical stripes at (40..63, 332).
	for x := 40; x < 64; x++ {
		want := losslessBlack
		if (x-40)%2 == 1 {
			want = losslessWhite
		}
		if f.SamplePixel(image.Pt(x, 332)) != want {
			return false
		}
	}
	return true
}

func matchesLosslessPage2SHM(f CapturedKittyFrame) bool {
	if f.Width != 640 || f.Height != 440 {
		return false
	}
	return f.SamplePixel(image.Pt(160, 220)) == losslessOrange &&
		f.SamplePixel(image.Pt(480, 220)) == losslessPurple
}

func matchesLosslessPage3SHM(f CapturedKittyFrame) bool {
	if f.Width != 640 || f.Height != 440 {
		return false
	}
	return f.SamplePixel(image.Pt(320, 220)) == losslessTeal
}
