//go:build linux

package e2e

import (
	"context"
	"image"
	"image/color"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/lw396/termcast-browser/internal/config"
	"github.com/lw396/termcast-browser/internal/media"
)

func TestE2EAdaptiveQualityThrottledSSHAndPresetSwitchingOverPTY(t *testing.T) {
	if _, err := os.Stat("/dev/shm"); err != nil {
		t.Skip("/dev/shm unavailable on this platform")
	}
	if _, err := media.DiscoverFFmpeg(); err != nil {
		t.Skipf("real ffmpeg unavailable: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()

	site := startAdaptiveQualityTestSite(t)
	h := NewHarness(t, testBinaryPath)
	h.StartServeReady(t, ctx, "--quic-addr", "off", "--codec", "h264", "--initial-url", site.URL)
	daemonPID := waitForDaemonPID(t, h)

	shim := NewImpairedSSHShim(t, h.TempDir)
	cfgPath := filepath.Join(h.TempDir, "adaptive-quality-config.json")
	if err := config.Save(cfgPath, config.Defaults()); err != nil {
		t.Fatalf("config.Save(defaults) error = %v", err)
	}

	viewer, err := h.StartAttachWithSSHBin(t, AttachSSHOptions{
		SSHBin:    shim.BinPath,
		Size:      pty.Winsize{Cols: 80, Rows: 24, X: 640, Y: 480},
		ExtraArgs: []string{"--config", cfgPath, "--codec", "h264"},
	})
	if err != nil {
		t.Fatalf("StartAttachWithSSHBin() error = %v", err)
	}
	defer viewer.Close()

	waitForRawMode(t, viewer)
	vt := NewVirtualKittyTerminal(viewer, VirtualKittyConfig{SupportSHM: true, SupportFile: true})

	sess := adaptiveE2ESession{
		viewer:    viewer,
		vt:        vt,
		site:      site,
		shim:      shim,
		harness:   h,
		daemonPID: daemonPID,
		cfgPath:   cfgPath,
	}
	verifyUnthrottledAutoCrispnessAndDiagnostics(t, sess)
	verifyMidSessionThrottleResponsivenessAndRecovery(t, sess)
	verifyLivePresetSwitchingAutoLowBalancedHigh(t, sess)
	verifyQualityChromaCleanExit(t, ctx, exitVerifyInput{
		viewer:    viewer,
		harness:   h,
		daemonPID: daemonPID,
	})
}

func TestE2EAdaptiveQualityLocalRawUnaffectedOverPTY(t *testing.T) {
	if _, err := os.Stat("/dev/shm"); err != nil {
		t.Skip("/dev/shm unavailable on this platform")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()

	site := startAdaptiveQualityTestSite(t)
	h := NewHarness(t, testBinaryPath)
	h.StartServeReady(t, ctx, "--quic-addr", "off", "--initial-url", site.URL)
	daemonPID := waitForDaemonPID(t, h)

	viewer, err := StartLocalAttachPTY(ctx, h, LocalAttachPTYOptions{
		Size: pty.Winsize{Cols: 80, Rows: 24, X: 640, Y: 480},
	})
	if err != nil {
		t.Fatalf("StartLocalAttachPTY() error = %v", err)
	}
	defer viewer.Close()

	waitForRawMode(t, viewer)
	vt := NewVirtualKittyTerminal(viewer, VirtualKittyConfig{SupportSHM: true, SupportFile: true})
	waitForQualitySHMFrameAfter(t, vt, qualitySHMExpect{
		label: "local raw crisp red/cyan chroma stripes",
		match: hasCrispRedCyanChromaStripes,
	})

	openOff := len(viewer.Output())
	writePTYBytes(t, viewer, "\x1b[44;5u")
	tail := waitForPTYOutputAfter(t, ptyOutputExpect{
		viewer: viewer,
		offset: openOff,
		wants:  []string{"Settings", "LOCAL", "raw", "uncompressed", "raw: uncompressed"},
	})
	plain := stripDiagnosticsANSI(tail)
	if strings.Contains(plain, "Network") {
		t.Fatalf("local raw settings modal unexpectedly reported remote Network diagnostics:\n%s", plain)
	}

	verifyQualityChromaCleanExit(t, ctx, exitVerifyInput{
		viewer:    viewer,
		harness:   h,
		daemonPID: daemonPID,
	})
}

type adaptiveE2ESession struct {
	viewer    *PTYProcess
	vt        *VirtualKittyTerminal
	site      *AdaptiveQualitySite
	shim      ImpairedSSHShim
	harness   *Harness
	daemonPID int
	cfgPath   string
}

func verifyUnthrottledAutoCrispnessAndDiagnostics(t *testing.T, s adaptiveE2ESession) {
	t.Helper()

	waitForQualitySHMFrameAfter(t, s.vt, qualitySHMExpect{
		label: "initial unthrottled auto crisp red/cyan stripes",
		match: hasCrispRedCyanChromaStripes,
	})

	minBeforeSelect := len(s.vt.Frames)
	dragSelectAdaptiveText(t, s.viewer)
	s.site.WaitFor(t, 8*time.Second, func(st AdaptivePageState) bool {
		return st.SelectedLen >= 8
	})
	waitForQualitySHMFrameAfter(t, s.vt, qualitySHMExpect{
		label:     "crisp blue-highlighted text selection without 4:2:0 bleed",
		minFrames: minBeforeSelect,
		match: func(f CapturedKittyFrame) bool {
			return hasCrispRedCyanChromaStripes(f) && hasCrispBlueTextSelection(f)
		},
	})

	minBeforeScroll := len(s.vt.Frames)
	sendSGRWheelDown(t, s.viewer, 5)
	s.site.WaitFor(t, 8*time.Second, func(st AdaptivePageState) bool {
		return st.ScrollY >= 200
	})
	waitForQualitySHMFrameAfter(t, s.vt, qualitySHMExpect{
		label:     "scrolled magenta band with crisp stripes",
		minFrames: minBeforeScroll,
		match: func(f CapturedKittyFrame) bool {
			return hasCrispRedCyanChromaStripes(f) && isScrolledMagentaBand(f.SamplePixel(image.Pt(320, 320)))
		},
	})

	openOff := len(s.viewer.Output())
	writePTYBytes(t, s.viewer, "\x1b[44;5u")
	diag := waitForAdaptiveModalDiag(t, adaptiveDiagExpect{
		viewer: s.viewer,
		offset: openOff,
		label:  "healthy fast link, PNG capture, and elevated adaptive tier in auto mode",
		match: func(d ParsedAdaptiveDiag) bool {
			return d.LinkState == "fast" &&
				(d.AdaptiveTier == "ultra" || d.AdaptiveTier == "high") &&
				d.CaptureFormat == "png" && d.TargetFPS == 30 &&
				strings.Contains(d.RawPlain, "‹ auto ›") &&
				strings.Contains(d.RawPlain, "SSH (e2e-host)")
		},
	})
	t.Logf("unthrottled auto diagnostics: link=%s rtt=%.1fms minRTT=%.1fms bwe=%.0fkbps bitrate=%dkbps tier=%s capture=%s@%dfps",
		diag.LinkState, diag.RTTMs, diag.MinRTTMs, diag.EstimatedKbps, diag.BitrateKbps, diag.AdaptiveTier, diag.CaptureFormat, diag.TargetFPS)

	writePTYBytes(t, s.viewer, "\x1b[27u")
}

func verifyMidSessionThrottleResponsivenessAndRecovery(t *testing.T, s adaptiveE2ESession) {
	t.Helper()

	// Enable active motion and inject bandwidth cap + latency spike mid-session.
	writePTYBytes(t, s.viewer, "m")
	s.site.WaitFor(t, 5*time.Second, func(st AdaptivePageState) bool { return st.MotionOn })

	throttleOutStart := len(s.viewer.Output())
	s.shim.Set(t, SSHImpairment{
		BandwidthKbps: 500,
		OneWayDelayMs: 65,
		BurstBytes:    4096,
	})

	delivered := waitForNewSHMFrames(t, s.vt, 4)
	t.Logf("delivered %d new SHM frames while throttled (500 kbps, 65ms one-way)", delivered)

	openThrottledOff := len(s.viewer.Output())
	writePTYBytes(t, s.viewer, "\x1b[44;5u")
	throttledDiag := waitForAdaptiveModalDiag(t, adaptiveDiagExpect{
		viewer:  s.viewer,
		offset:  openThrottledOff,
		timeout: 15 * time.Second,
		label:   "congested link, reduced tier/fps, and jpeg capture under throttle/latency spike",
		match: func(d ParsedAdaptiveDiag) bool {
			return d.LinkState == "congested" &&
				d.RTTMs >= 50.0 &&
				(d.AdaptiveTier == "low" || d.AdaptiveTier == "balanced") &&
				d.CaptureFormat == "jpeg" &&
				d.TargetFPS > 0 && d.TargetFPS <= 20
		},
	})
	t.Logf("throttled auto diagnostics: link=%s rtt=%.1fms minRTT=%.1fms bwe=%.0fkbps bitrate=%dkbps tier=%s capture=%s@%dfps",
		throttledDiag.LinkState, throttledDiag.RTTMs, throttledDiag.MinRTTMs,
		throttledDiag.EstimatedKbps, throttledDiag.BitrateKbps, throttledDiag.AdaptiveTier,
		throttledDiag.CaptureFormat, throttledDiag.TargetFPS)

	if strings.Contains(s.viewer.Output()[throttleOutStart:], "Reconnecting") {
		t.Fatal("mid-session throttling unexpectedly caused session drop / reconnect")
	}

	// Close modal, lift impairment, and stop full-motion animation so link and pixel clarity recover.
	writePTYBytes(t, s.viewer, "\x1b[27u")
	s.shim.Set(t, SSHImpairment{})
	writePTYBytes(t, s.viewer, "m")
	s.site.WaitFor(t, 5*time.Second, func(st AdaptivePageState) bool { return !st.MotionOn })

	minAfterRecover := len(s.vt.Frames)
	waitForQualitySHMFrameAfter(t, s.vt, qualitySHMExpect{
		label:     "post-throttle recovered crisp RGBA stripes and blue selection",
		minFrames: minAfterRecover,
		match: func(f CapturedKittyFrame) bool {
			return hasCrispRedCyanChromaStripes(f) &&
				hasCrispBlueTextSelection(f) &&
				isScrolledMagentaBand(f.SamplePixel(image.Pt(320, 320)))
		},
	})

	openRecoverOff := len(s.viewer.Output())
	writePTYBytes(t, s.viewer, "\x1b[44;5u")
	recoveredDiag := waitForAdaptiveModalDiag(t, adaptiveDiagExpect{
		viewer:  s.viewer,
		offset:  openRecoverOff,
		timeout: 18 * time.Second,
		label:   "recovered fast link and PNG 30fps capture after lifting throttle",
		match: func(d ParsedAdaptiveDiag) bool {
			return d.LinkState == "fast" && d.CaptureFormat == "png" && d.TargetFPS == 30
		},
	})
	t.Logf("recovered auto diagnostics: link=%s rtt=%.1fms minRTT=%.1fms bwe=%.0fkbps bitrate=%dkbps tier=%s capture=%s@%dfps",
		recoveredDiag.LinkState, recoveredDiag.RTTMs, recoveredDiag.MinRTTMs,
		recoveredDiag.EstimatedKbps, recoveredDiag.BitrateKbps, recoveredDiag.AdaptiveTier,
		recoveredDiag.CaptureFormat, recoveredDiag.TargetFPS)
}

func verifyLivePresetSwitchingAutoLowBalancedHigh(t *testing.T, s adaptiveE2ESession) {
	t.Helper()

	// Modal is open from recovery check on Zoom (row 0); move 2 rows down to Video Quality (row 2).
	steps := []struct {
		keys       string
		wantPreset string
		wants      []string
	}{
		{keys: "jj\x1b[C", wantPreset: config.QualityLow, wants: []string{"‹ low ›", "(low)", "Saved"}},
		{keys: "\x1b[C", wantPreset: config.QualityBalanced, wants: []string{"‹ balanced ›", "(balanced)", "Saved"}},
		{keys: "\x1b[C", wantPreset: config.QualityHigh, wants: []string{"‹ high ›", "4:4:4", "Saved"}},
		{keys: "\x1b[C", wantPreset: config.QualityAuto, wants: []string{"‹ auto ›", "Saved"}},
	}

	for _, step := range steps {
		off := len(s.viewer.Output())
		writePTYBytes(t, s.viewer, step.keys)
		tail := waitForPTYOutputAfter(t, ptyOutputExpect{
			viewer: s.viewer,
			offset: off,
			wants:  step.wants,
		})
		if strings.Contains(tail, "Reconnecting") {
			t.Fatalf("live switch to %q unexpectedly triggered reconnect:\n%s", step.wantPreset, tail)
		}
		if cfg := loadSettingsConfig(t, s.cfgPath); cfg.Quality != step.wantPreset {
			t.Fatalf("persisted quality after switch = %q, want %q", cfg.Quality, step.wantPreset)
		}
	}

	minAfterSwitch := len(s.vt.Frames)
	writePTYBytes(t, s.viewer, "\x1b[27u")
	waitForQualitySHMFrameAfter(t, s.vt, qualitySHMExpect{
		label:     "crisp SHM frame after live auto/low/balanced/high/auto switches",
		minFrames: minAfterSwitch,
		match: func(f CapturedKittyFrame) bool {
			return hasCrispRedCyanChromaStripes(f) &&
				isScrolledMagentaBand(f.SamplePixel(image.Pt(320, 320))) &&
				f.SamplePixel(image.Pt(10, 10)) != (color.RGBA{})
		},
	})
	if gotPID := s.harness.DaemonPID(); gotPID != s.daemonPID {
		t.Fatalf("Host Daemon PID changed across adaptive quality session: got %d, want %d", gotPID, s.daemonPID)
	}
}

func TestE2EAdaptiveQualityHotspotActionLatencyOverPTY(t *testing.T) {
	if _, err := os.Stat("/dev/shm"); err != nil {
		t.Skip("/dev/shm unavailable on this platform")
	}
	if _, err := media.DiscoverFFmpeg(); err != nil {
		t.Skipf("real ffmpeg unavailable: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/step" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(hotspotLatencyPageHTML))
	}))
	defer srv.Close()

	h := NewHarness(t, testBinaryPath)
	h.StartServeReady(t, ctx, "--quic-addr", "off", "--codec", "h264", "--initial-url", srv.URL)
	shim := NewImpairedSSHShim(t, h.TempDir)
	shim.Set(t, SSHImpairment{BandwidthKbps: 1500, OneWayDelayMs: 40, BurstBytes: 8192})

	cfgPath := filepath.Join(h.TempDir, "hotspot-config.json")
	if err := config.Save(cfgPath, config.Defaults()); err != nil {
		t.Fatalf("config.Save(defaults) error = %v", err)
	}

	viewer, err := h.StartAttachWithSSHBin(t, AttachSSHOptions{
		SSHBin:    shim.BinPath,
		Size:      pty.Winsize{Cols: 120, Rows: 36, X: 1600, Y: 1000},
		ExtraArgs: []string{"--config", cfgPath, "--codec", "h264"},
	})
	if err != nil {
		t.Fatalf("StartAttachWithSSHBin() error = %v", err)
	}
	defer viewer.Close()

	waitForRawMode(t, viewer)
	vt := NewVirtualKittyTerminal(viewer, VirtualKittyConfig{SupportSHM: true, SupportFile: true})
	waitForQualitySHMFrameAfter(t, vt, qualitySHMExpect{
		label: "initial HiDPI hotspot red frame",
		match: matchSolidCornerColor(color.RGBA{R: 0xd9, G: 0x26, B: 0x26, A: 255}),
	})

	time.Sleep(1500 * time.Millisecond)
	for range 6 {
		writePTYBytes(t, viewer, "\x1b[<65;40;15M")
		time.Sleep(50 * time.Millisecond)
	}

	t1 := time.Now()
	minF1 := len(vt.Frames)
	writePTYBytes(t, viewer, "n")
	waitForQualitySHMFrameAfter(t, vt, qualitySHMExpect{
		label:     "post-scroll green frame on hotspot",
		minFrames: minF1,
		match:     matchSolidCornerColor(color.RGBA{R: 0x1f, G: 0xa8, B: 0x4a, A: 255}),
	})
	dur1 := time.Since(t1)

	time.Sleep(1200 * time.Millisecond)
	t2 := time.Now()
	minF2 := len(vt.Frames)
	writePTYBytes(t, viewer, "n")
	waitForQualitySHMFrameAfter(t, vt, qualitySHMExpect{
		label:     "post-idle blue frame on hotspot",
		minFrames: minF2,
		match:     matchSolidCornerColor(color.RGBA{R: 0x26, G: 0x68, B: 0xe6, A: 255}),
	})
	dur2 := time.Since(t2)

	t.Logf("hotspot (1.5Mbps, 80ms RTT, 1600x1000) latency: after-scroll=%v, after-idle=%v", dur1, dur2)
	if dur1 > 2*time.Second || dur2 > 1500*time.Millisecond {
		t.Fatalf("hotspot action latency regressed: after-scroll=%v (want <=2s), after-idle=%v (want <=1.5s)", dur1, dur2)
	}
}
