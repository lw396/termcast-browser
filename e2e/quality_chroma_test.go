//go:build linux

package e2e

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/lw396/termcast-browser/internal/config"
	"github.com/lw396/termcast-browser/internal/media"
)

func TestE2EQualityChromaHighPresetAndLiveSwitchingOverPTY(t *testing.T) {
	realFFmpeg, err := media.DiscoverFFmpeg()
	if err != nil {
		t.Skipf("real ffmpeg unavailable: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	shim := writeHWCapableE2EFFmpegShim(t, realFFmpeg)
	site := startQualityChromaTestSite(t)
	h := NewHarness(t, testBinaryPath)
	h.startServeWithEnv(t, ctx, serveWithEnvOptions{
		env: envWithPrependedPath(h.Env(), shim.BinDir),
		args: []string{
			"--quic-addr", "off",
			"--codec", "h264",
			"--hwaccel", "auto",
			"--initial-url", site.URL,
		},
	})
	daemonPID := waitForDaemonPID(t, h)
	cfgPath := filepath.Join(h.TempDir, "quality-chroma-config.json")
	initPrefs := config.Defaults()
	initPrefs.Quality = config.QualityHigh
	if err := config.Save(cfgPath, initPrefs); err != nil {
		t.Fatalf("config.Save(high) error = %v", err)
	}

	viewer, err := h.StartAttach(
		ctx,
		pty.Winsize{Cols: 80, Rows: 24, X: 640, Y: 480},
		"--config", cfgPath,
		"--codec", "h264",
	)
	if err != nil {
		t.Fatalf("StartAttach(high) error = %v", err)
	}
	defer viewer.Close()

	waitForRawMode(t, viewer)
	vt := NewVirtualKittyTerminal(viewer, VirtualKittyConfig{SupportSHM: true, SupportFile: true})
	waitForQualitySHMFrameAfter(t, vt, qualitySHMExpect{
		label: "initial high quality 4:4:4 SHM frame",
		match: matchesQualityChromaSHM,
	})

	sess := qualityChromaSession{
		viewer:    viewer,
		vt:        vt,
		shim:      shim,
		harness:   h,
		daemonPID: daemonPID,
		cfgPath:   cfgPath,
	}
	verifyHighPresetToBalancedSwitch(t, sess)
	verifyBalancedBackToHighSwitch(t, sess)

	verifyQualityChromaCleanExit(t, ctx, exitVerifyInput{
		viewer:    viewer,
		harness:   h,
		daemonPID: daemonPID,
	})
}

type qualityChromaSession struct {
	viewer    *PTYProcess
	vt        *VirtualKittyTerminal
	shim      fakeFFmpegShim
	harness   *Harness
	daemonPID int
	cfgPath   string
}

func verifyHighPresetToBalancedSwitch(t *testing.T, s qualityChromaSession) {
	t.Helper()

	initialLog := waitForShimLogContains(t, s.shim, []string{"-c:v libx264", "-pix_fmt yuv444p"})
	if strings.Contains(initialLog, "-c:v h264_nvenc") || strings.Contains(initialLog, "-c:v h264_vaapi") {
		t.Fatalf("high quality startup unexpectedly used 4:2:0 HW encoder:\n%s", initialLog)
	}

	openOff := len(s.viewer.Output())
	writePTYBytes(t, s.viewer, "\x1b[44;5u")
	waitForPTYOutputAfter(t, ptyOutputExpect{
		viewer: s.viewer,
		offset: openOff,
		wants:  []string{"Settings", "SSH (e2e-host)", "h264 4:4:4 (libx264)", "‹ high › (4:4:4)"},
	})

	balOff := len(s.viewer.Output())
	writePTYBytes(t, s.viewer, "jj\x1b[D")
	balTail := waitForPTYOutputAfter(t, ptyOutputExpect{
		viewer: s.viewer,
		offset: balOff,
		wants:  []string{"h264 4:2:0 (h264_nvenc)", "‹ balanced › (4:2:0)", "Saved"},
	})
	if strings.Contains(balTail, "Reconnecting") {
		t.Fatalf("switching quality high -> balanced unexpectedly triggered reconnect:\n%s", balTail)
	}
	if cfg := loadSettingsConfig(t, s.cfgPath); cfg.Quality != config.QualityBalanced {
		t.Fatalf("persisted quality after balanced switch = %q, want %q", cfg.Quality, config.QualityBalanced)
	}

	minAfterBalanced := len(s.vt.Frames)
	writePTYBytes(t, s.viewer, "\x1b[27u")
	waitForQualitySHMFrameAfter(t, s.vt, qualitySHMExpect{
		label:     "SHM frame after switching to balanced HW 4:2:0",
		minFrames: minAfterBalanced,
		match:     matchesQualityChromaSHM,
	})
	waitForShimLogContains(t, s.shim, []string{"-c:v h264_nvenc"})
}

func verifyBalancedBackToHighSwitch(t *testing.T, s qualityChromaSession) {
	t.Helper()

	open2Off := len(s.viewer.Output())
	writePTYBytes(t, s.viewer, "\x1b[44;5u")
	waitForPTYOutputAfter(t, ptyOutputExpect{
		viewer: s.viewer,
		offset: open2Off,
		wants:  []string{"h264 4:2:0 (h264_nvenc)", "‹ balanced › (4:2:0)"},
	})

	highOff := len(s.viewer.Output())
	writePTYBytes(t, s.viewer, "\x1b[C")
	highTail := waitForPTYOutputAfter(t, ptyOutputExpect{
		viewer: s.viewer,
		offset: highOff,
		wants:  []string{"h264 4:4:4 (libx264)", "‹ high › (4:4:4)", "Saved"},
	})
	if strings.Contains(highTail, "Reconnecting") {
		t.Fatalf("switching quality balanced -> high unexpectedly triggered reconnect:\n%s", highTail)
	}
	if cfg := loadSettingsConfig(t, s.cfgPath); cfg.Quality != config.QualityHigh {
		t.Fatalf("persisted quality after high switch = %q, want %q", cfg.Quality, config.QualityHigh)
	}

	minAfterHigh := len(s.vt.Frames)
	writePTYBytes(t, s.viewer, "\x1b[27u")
	waitForQualitySHMFrameAfter(t, s.vt, qualitySHMExpect{
		label:     "SHM frame after switching back to high 4:4:4",
		minFrames: minAfterHigh,
		match:     matchesQualityChromaSHM,
	})
	if gotPID := s.harness.DaemonPID(); gotPID != s.daemonPID {
		t.Fatalf("Host Daemon PID changed during live quality switching: got %d, want %d", gotPID, s.daemonPID)
	}
}

func verifyQualityChromaCleanExit(t *testing.T, ctx context.Context, in exitVerifyInput) {
	t.Helper()

	viewerPID := in.viewer.PID()
	writePTYBytes(t, in.viewer, "\x1b[92;5u")
	waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
	defer waitCancel()
	if err := in.viewer.Wait(waitCtx); err != nil {
		t.Fatalf("viewer exit error = %v", err)
	}

	restored, err := ReadPTYTermios(in.viewer)
	if err != nil {
		t.Fatalf("ReadPTYTermios() error = %v", err)
	}
	if !restored.IsCanonicalEcho() {
		t.Fatalf("PTY termios not restored after Ctrl+\\ exit: %+v", restored)
	}
	leaked, err := HasLeakedSHMForPID(viewerPID)
	if err != nil {
		t.Fatalf("HasLeakedSHMForPID(%d) error = %v", viewerPID, err)
	}
	if len(leaked) > 0 {
		t.Fatalf("leaked SHM segments after viewer exit: %v", leaked)
	}
	if gotPID := in.harness.DaemonPID(); gotPID != in.daemonPID {
		t.Fatalf("Host Daemon PID changed after viewer exit: got %d, want %d", gotPID, in.daemonPID)
	}
	verifyDaemonAcceptsSession(t, in.harness.SocketPath)
}
