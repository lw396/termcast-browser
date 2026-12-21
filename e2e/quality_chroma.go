//go:build linux

package e2e

import (
	"fmt"
	"image"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const qualityChromaPageHTML = `<!doctype html>
<html>
<head><title>Quality Chroma Test</title></head>
<body style="margin:0;padding:0;overflow:hidden;position:relative;width:100vw;height:100vh;background:#10141c;">
  <div style="position:fixed;left:0;top:0;width:50%;height:50%;background:#e02020;"></div>
  <div style="position:fixed;left:50%;top:0;width:50%;height:50%;background:#2040e0;"></div>
  <div style="position:fixed;left:0;top:50%;width:50%;height:50%;background:#10141c;font:13px/16px monospace;padding:10px;box-sizing:border-box;">
    <div style="color:#ff4d6d;">const chroma = "4:4:4";</div>
    <div style="color:#00e5ff;">fn render(px: RGBA) -&gt; Crisp {}</div>
    <div style="color:#ffd166;">// sharp colored text under H.264</div>
  </div>
  <canvas id="chroma-stripes" width="96" height="64" style="position:fixed;left:360px;top:270px;width:96px;height:64px;image-rendering:pixelated;"></canvas>
  <div id="pulse" style="position:fixed;right:6px;bottom:6px;width:12px;height:12px;background:#ffffff;"></div>
  <script>
    const c = document.getElementById('chroma-stripes');
    const ctx = c.getContext('2d');
    for (let x = 0; x < 96; x++) {
      ctx.fillStyle = (x % 2 === 0) ? '#ff2040' : '#00e5ff';
      ctx.fillRect(x, 0, 1, 64);
    }
    let tick = 0;
    const pulse = document.getElementById('pulse');
    setInterval(() => {
      tick++;
      pulse.style.background = (tick % 2 === 0) ? '#ffffff' : '#20c840';
    }, 180);
  </script>
</body>
</html>`

func startQualityChromaTestSite(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(qualityChromaPageHTML))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func writeHWCapableE2EFFmpegShim(t *testing.T, realFFmpeg string) fakeFFmpegShim {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "fake-hw-ffmpeg-bin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s) error = %v", dir, err)
	}
	logPath := filepath.Join(t.TempDir(), "ffmpeg-quality-chroma.log")
	script := fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
case " $* " in
  *" -c:v h264_nvenc "*)
    size="640x440"
    prev=""
    for arg in "$@"; do
      if [ "$prev" = "-s" ]; then
        size="$arg"
      fi
      prev="$arg"
    done
    case " $* " in
      *" -frames:v 1 "*)
        exec %q -hide_banner -loglevel error -f rawvideo -pix_fmt rgba -s "$size" -r 30 -i pipe:0 -frames:v 1 -c:v libx264 -preset ultrafast -tune zerolatency -pix_fmt yuv420p -f flv pipe:1
        ;;
      *)
        exec %q -hide_banner -loglevel error -f rawvideo -pix_fmt rgba -s "$size" -r 30 -i pipe:0 -c:v libx264 -preset ultrafast -tune zerolatency -pix_fmt yuv420p -f flv pipe:1
        ;;
    esac
    ;;
esac
exec %q "$@"
`, logPath, realFFmpeg, realFFmpeg, realFFmpeg)

	shimPath := filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(shimPath, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile(%s) error = %v", shimPath, err)
	}
	return fakeFFmpegShim{BinDir: dir, LogPath: logPath}
}

type qualitySHMExpect struct {
	label     string
	minFrames int
	match     func(CapturedKittyFrame) bool
}

func waitForQualitySHMFrameAfter(t *testing.T, vt *VirtualKittyTerminal, want qualitySHMExpect) CapturedKittyFrame {
	t.Helper()
	var matched CapturedKittyFrame
	var last CapturedKittyFrame
	waitForCondition(t, 12*time.Second, func() error {
		if err := vt.Step(); err != nil {
			return err
		}
		for i := len(vt.Frames) - 1; i >= want.minFrames; i-- {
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
		return fmt.Errorf("SHM frames (%d, need >%d) do not satisfy %s (last %dx%d topLeft=%v topRight=%v botLeft=%v)",
			len(vt.Frames), want.minFrames, want.label, last.Width, last.Height,
			last.SamplePixel(image.Pt(160, 110)),
			last.SamplePixel(image.Pt(480, 110)),
			last.SamplePixel(image.Pt(160, 380)),
		)
	})
	return matched
}

func matchesQualityChromaSHM(f CapturedKittyFrame) bool {
	if f.Width != 640 || f.Height != 440 {
		return false
	}
	topLeft := f.SamplePixel(image.Pt(160, 110))
	topRight := f.SamplePixel(image.Pt(480, 110))
	botLeft := f.SamplePixel(image.Pt(160, 380))
	isDarkPanel := botLeft.R < 45 && botLeft.G < 50 && botLeft.B < 65
	return isRedPixel(topLeft) && isBluePixel(topRight) && isDarkPanel
}

func waitForShimLogContains(t *testing.T, shim fakeFFmpegShim, wants []string) string {
	t.Helper()
	var matched string
	waitForCondition(t, 10*time.Second, func() error {
		data, err := os.ReadFile(shim.LogPath)
		if err != nil {
			return err
		}
		text := string(data)
		for _, want := range wants {
			if !strings.Contains(text, want) {
				return fmt.Errorf("ffmpeg shim log missing %q:\n%s", want, text)
			}
		}
		matched = text
		return nil
	})
	return matched
}
