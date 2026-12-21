//go:build linux

package e2e

import (
	"context"
	"image"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/lw396/termcast-browser/internal/config"
)

func TestE2ESettingsModalLocalLifecycleDPRCodecPersistenceAndExitOverPTY(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 75*time.Second)
	defer cancel()

	site := NewSettingsTestSite(t)
	cdpAddr := ReserveLocalAddr(t)
	h := NewHarness(t, testBinaryPath)
	h.StartServeReady(t, ctx, "--cdp-addr", cdpAddr, "--initial-url", site.BaseURL+"/page1")
	daemonPID := waitForDaemonPID(t, h)
	cfgPath := filepath.Join(h.TempDir, "settings-config.json")

	winSize := pty.Winsize{Cols: 80, Rows: 24, X: 800, Y: 480}
	viewer, err := StartLocalAttachPTY(ctx, h, LocalAttachPTYOptions{
		Size:      winSize,
		ExtraArgs: []string{"--config", cfgPath},
	})
	if err != nil {
		t.Fatalf("StartLocalAttachPTY() error = %v", err)
	}
	defer viewer.Close()

	waitForRawMode(t, viewer)
	site.WaitFor(t, 12*time.Second, func(s SettingsPageState) bool {
		return s.Path == "/page1" && s.InnerWidth == 800 && s.InnerHeight == 440 && s.DPR == 1
	})
	waitForPTYContains(t, viewer, "Settings Primary", "⚙")
	waitForKittyDimensions(t, viewer, image.Pt(800, 440))

	verifySettingsOpenDPRAndEscRestore(t, settingsLocalCheck{
		viewer:  viewer,
		site:    site,
		cdpAddr: cdpAddr,
		cfgPath: cfgPath,
	})
	verifySettingsCodecSwitchPreservesFocusAndDaemon(t, settingsCodecCheck{
		viewer:    viewer,
		site:      site,
		harness:   h,
		daemonPID: daemonPID,
		cfgPath:   cfgPath,
	})
	verifyExitFromSettingsModalRestoresPTY(t, ctx, exitVerifyInput{
		viewer:    viewer,
		harness:   h,
		daemonPID: daemonPID,
	})
	verifySettingsPersistenceAndCLIOverride(t, ctx, settingsReloadCheck{
		harness:   h,
		site:      site,
		cfgPath:   cfgPath,
		winSize:   winSize,
		daemonPID: daemonPID,
	})
}

type settingsLocalCheck struct {
	viewer  *PTYProcess
	site    *SettingsTestSite
	cdpAddr string
	cfgPath string
}

func verifySettingsOpenDPRAndEscRestore(t *testing.T, c settingsLocalCheck) {
	t.Helper()

	// Open Settings Modal via SGR click on Top Bar ⚙ button (col 79, row 2).
	openOff := len(c.viewer.Output())
	writeSGRClick(t, c.viewer, image.Pt(79, 2))
	waitForPTYOutputAfter(t, ptyOutputExpect{
		viewer: c.viewer,
		offset: openOff,
		wants:  []string{"\x1b_Ga=d,", "Settings", "LOCAL", "raw", c.cdpAddr, "800×440", "1x"},
	})

	// Click inside the modal card over the full-viewport clickable page: must not leak.
	writeSGRClick(t, c.viewer, image.Pt(40, 7))
	if clicks := c.site.Snapshot().Clicks; clicks != 0 {
		t.Fatalf("clicks leaked while Settings Modal open: got %d, want 0", clicks)
	}

	// Select DPR (ArrowDown) and step auto -> 3 -> 2 (ArrowLeft twice).
	dprOff := len(c.viewer.Output())
	writePTYBytes(t, c.viewer, "\x1b[B\x1b[D\x1b[D")
	c.site.WaitFor(t, 10*time.Second, func(s SettingsPageState) bool {
		return s.InnerWidth == 400 && s.InnerHeight == 220 && s.DPR == 2
	})
	waitForPTYOutputAfter(t, ptyOutputExpect{
		viewer: c.viewer,
		offset: dprOff,
		wants:  []string{"‹ 2 ›", "400×220 (2x)", "Saved"},
	})
	if cfg := loadSettingsConfig(t, c.cfgPath); cfg.DPR != "2" {
		t.Fatalf("persisted config DPR = %q, want %q", cfg.DPR, "2")
	}
	if clicks := c.site.Snapshot().Clicks; clicks != 0 {
		t.Fatalf("clicks leaked during DPR interaction: got %d, want 0", clicks)
	}

	// Close Settings Modal via Esc and verify instant Kitty frame restoration without corrupting Top Bar.
	closeOff := len(c.viewer.Output())
	writePTYBytes(t, c.viewer, "\x1b[27u")
	waitForPTYOutputAfter(t, ptyOutputExpect{
		viewer: c.viewer,
		offset: closeOff,
		wants:  []string{"\x1b_Ga=T,", "Settings Primary", "⚙"},
	})
}

type settingsCodecCheck struct {
	viewer    *PTYProcess
	site      *SettingsTestSite
	harness   *Harness
	daemonPID int
	cfgPath   string
}

func verifySettingsCodecSwitchPreservesFocusAndDaemon(t *testing.T, c settingsCodecCheck) {
	t.Helper()

	// Open a second tab so Focused Page preservation across reconnect is verified.
	writePTYBytes(t, c.viewer, "\x1b[116;6u")
	waitForPTYContains(t, c.viewer, "New Tab")
	writePTYBytes(t, c.viewer, "\x1b[108;6u"+c.site.BaseURL+"/page2\r")
	waitForPTYContains(t, c.viewer, "Settings Secondary")
	c.site.WaitFor(t, 10*time.Second, func(s SettingsPageState) bool {
		return s.Path == "/page2" && s.InnerWidth == 400 && s.DPR == 2
	})
	waitForLatestKittyColor(t, c.viewer, colorMatcher{label: "green page2 before codec switch", match: isGreenPixel})

	// Open Settings Modal via Ctrl+, (selection resumes on DPR row 1) and move 3 rows down to Preferred Codec (row 4),
	// then ArrowLeft wraps auto -> vp8.
	openOff := len(c.viewer.Output())
	writePTYBytes(t, c.viewer, "\x1b[44;5u")
	waitForPTYOutputAfter(t, ptyOutputExpect{
		viewer: c.viewer,
		offset: openOff,
		wants:  []string{"Preferred Codec", "‹ auto › (raw)"},
	})

	codecOff := len(c.viewer.Output())
	start := time.Now()
	writePTYBytes(t, c.viewer, "jjj\x1b[D")
	tail := waitForPTYOutputAfter(t, ptyOutputExpect{
		viewer: c.viewer,
		offset: codecOff,
		wants:  []string{"‹ vp8 ›", "vp8", "kbps"},
	})
	if elapsed := time.Since(start); elapsed > 8*time.Second {
		t.Fatalf("codec switch reconnect took %s, want fast zero-backoff reconnect", elapsed)
	}
	if strings.Contains(tail, "Reconnecting in") {
		t.Fatalf("codec switch unexpectedly entered backoff prompt:\n%s", tail)
	}
	if gotPID := c.harness.DaemonPID(); gotPID != c.daemonPID {
		t.Fatalf("Host Daemon PID changed after codec switch: got %d, want %d", gotPID, c.daemonPID)
	}
	if cfg := loadSettingsConfig(t, c.cfgPath); cfg.Codec != "vp8" || cfg.DPR != "2" {
		t.Fatalf("persisted config after codec switch = %+v, want codec=vp8 dpr=2", cfg)
	}

	// Close modal via Esc: Focused Page (/page2 green) must remain active and render cleanly.
	closeOff := len(c.viewer.Output())
	writePTYBytes(t, c.viewer, "\x1b[27u")
	waitForPTYOutputAfter(t, ptyOutputExpect{
		viewer: c.viewer,
		offset: closeOff,
		wants:  []string{"\x1b_Ga=T,", "Settings Secondary"},
	})
	waitForLatestKittyColor(t, c.viewer, colorMatcher{label: "green page2 after codec switch", match: isGreenPixel})
}

func verifyExitFromSettingsModalRestoresPTY(t *testing.T, ctx context.Context, in exitVerifyInput) {
	t.Helper()

	openOff := len(in.viewer.Output())
	writePTYBytes(t, in.viewer, "\x1b[44;5u")
	waitForPTYOutputAfter(t, ptyOutputExpect{
		viewer: in.viewer,
		offset: openOff,
		wants:  []string{"Settings"},
	})

	verifyDirectCtrlBackslashExitFromOpenModal(t, ctx, in)
}

func verifyDirectCtrlBackslashExitFromOpenModal(t *testing.T, ctx context.Context, in exitVerifyInput) {
	t.Helper()

	writePTYBytes(t, in.viewer, "\x1b[92;5u")
	waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
	defer waitCancel()
	if err := in.viewer.Wait(waitCtx); err != nil {
		t.Fatalf("viewer exit from Settings Modal error = %v", err)
	}

	restored, err := ReadPTYTermios(in.viewer)
	if err != nil {
		t.Fatalf("ReadPTYTermios() error = %v", err)
	}
	if !restored.IsCanonicalEcho() {
		t.Fatalf("PTY termios not restored after Ctrl+\\ from Settings Modal: %+v", restored)
	}
	out := in.viewer.Output()
	for _, want := range []string{"\x1b[?2004l", "\x1b[?1049l", "\x1b[<u", "\x1b[?1006l"} {
		if !strings.Contains(out, want) {
			t.Fatalf("PTY output missing restore sequence %q", want)
		}
	}
	if gotPID := in.harness.DaemonPID(); gotPID != in.daemonPID {
		t.Fatalf("Host Daemon PID changed after exit: got %d, want %d", gotPID, in.daemonPID)
	}
	verifyDaemonAcceptsSession(t, in.harness.SocketPath)
}

type settingsReloadCheck struct {
	harness   *Harness
	site      *SettingsTestSite
	cfgPath   string
	winSize   pty.Winsize
	daemonPID int
}

func verifySettingsPersistenceAndCLIOverride(t *testing.T, ctx context.Context, c settingsReloadCheck) {
	t.Helper()

	// 1. Relaunch attach pointing at same --config: persisted dpr=2 and codec=vp8 load automatically.
	v2, err := StartLocalAttachPTY(ctx, c.harness, LocalAttachPTYOptions{
		Size:      c.winSize,
		ExtraArgs: []string{"--config", c.cfgPath},
	})
	if err != nil {
		t.Fatalf("StartLocalAttachPTY(relaunch) error = %v", err)
	}
	defer v2.Close()

	waitForRawMode(t, v2)
	c.site.WaitFor(t, 10*time.Second, func(s SettingsPageState) bool {
		return s.InnerWidth == 400 && s.InnerHeight == 220 && s.DPR == 2
	})
	open2Off := len(v2.Output())
	writePTYBytes(t, v2, "\x1b[44;5u")
	waitForPTYOutputAfter(t, ptyOutputExpect{
		viewer: v2,
		offset: open2Off,
		wants:  []string{"‹ 2 ›", "‹ vp8 ›", "vp8", "400×220 (2x)"},
	})

	writePTYBytes(t, v2, "\x1b[92;5u")
	waitCtx2, cancel2 := context.WithTimeout(ctx, 5*time.Second)
	defer cancel2()
	if err := v2.Wait(waitCtx2); err != nil {
		t.Fatalf("v2 exit error = %v", err)
	}

	// 2. Relaunch with explicit --dpr 1: overrides config file DPR while preserving persisted codec=vp8.
	v3, err := StartLocalAttachPTY(ctx, c.harness, LocalAttachPTYOptions{
		Size:      c.winSize,
		ExtraArgs: []string{"--config", c.cfgPath, "--dpr", "1"},
	})
	if err != nil {
		t.Fatalf("StartLocalAttachPTY(--dpr 1 override) error = %v", err)
	}
	defer v3.Close()

	waitForRawMode(t, v3)
	c.site.WaitFor(t, 10*time.Second, func(s SettingsPageState) bool {
		return s.InnerWidth == 800 && s.InnerHeight == 440 && s.DPR == 1
	})
	open3Off := len(v3.Output())
	writePTYBytes(t, v3, "\x1b[44;5u")
	waitForPTYOutputAfter(t, ptyOutputExpect{
		viewer: v3,
		offset: open3Off,
		wants:  []string{"‹ 1 ›", "800×440 (1x)", "‹ vp8 ›", "vp8"},
	})

	// 3. Trigger Reset to Defaults (wrap up with k -> Enter): restores defaults on disk and reconnects vp8 -> raw.
	resetOff := len(v3.Output())
	writePTYBytes(t, v3, "k\r")
	waitForPTYOutputAfter(t, ptyOutputExpect{
		viewer: v3,
		offset: resetOff,
		wants:  []string{"‹ auto › (1x)", "‹ auto › (raw)", "Defaults restored"},
	})
	if got := loadSettingsConfig(t, c.cfgPath); got != config.Defaults() {
		t.Fatalf("config after Reset to Defaults = %+v, want %+v", got, config.Defaults())
	}
	if gotPID := c.harness.DaemonPID(); gotPID != c.daemonPID {
		t.Fatalf("Host Daemon PID changed after Reset to Defaults: got %d, want %d", gotPID, c.daemonPID)
	}

	writePTYBytes(t, v3, "\x1b[92;5u")
	waitCtx3, cancel3 := context.WithTimeout(ctx, 5*time.Second)
	defer cancel3()
	if err := v3.Wait(waitCtx3); err != nil {
		t.Fatalf("v3 exit error = %v", err)
	}
}

func TestE2ESettingsModalRemoteQUICStatusAndToggleOverPTY(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	page := NewInteractionPage(t)
	h := NewHarness(t, testBinaryPath)
	h.StartServeReady(t, ctx, "--quic-addr", "127.0.0.1:0", "--initial-url", page.URL, "--codec", "vp8")
	daemonPID := waitForDaemonPID(t, h)
	cfgPath := filepath.Join(h.TempDir, "remote-settings.json")

	shim := WriteTrackingSSHShim(t, h.TempDir)
	viewer, err := h.StartAttachWithSSHBin(t, AttachSSHOptions{
		SSHBin:    shim.BinPath,
		Size:      pty.Winsize{Cols: 80, Rows: 24, X: 800, Y: 480},
		ExtraArgs: []string{"--config", cfgPath, "--codec", "vp8"},
	})
	if err != nil {
		t.Fatalf("StartAttachWithSSHBin() error = %v", err)
	}
	defer viewer.Close()

	waitForRawMode(t, viewer)
	waitForKittyDimensions(t, viewer, image.Pt(800, 440))
	shim.WaitExited(t, 5*time.Second)

	// Open Settings Modal: must display QUIC (e2e-host) and QUIC Acceleration [ on ].
	openOff := len(viewer.Output())
	writePTYBytes(t, viewer, "\x1b[44;5u")
	waitForPTYOutputAfter(t, ptyOutputExpect{
		viewer: viewer,
		offset: openOff,
		wants:  []string{"QUIC (e2e-host)", "QUIC Acceleration", "[ on ]"},
	})

	// Navigate to QUIC Acceleration (5 downs: Zoom -> DPR -> Quality -> Graphics -> Codec -> QUIC) and toggle off.
	offOut := len(viewer.Output())
	writePTYBytes(t, viewer, "jjjjj\r")
	offTail := waitForPTYOutputAfter(t, ptyOutputExpect{
		viewer: viewer,
		offset: offOut,
		wants:  []string{"SSH (e2e-host)", "[ off ]"},
	})
	if strings.Contains(offTail, "Reconnecting in") {
		t.Fatalf("QUIC toggle off unexpectedly entered backoff prompt:\n%s", offTail)
	}
	if cfg := loadSettingsConfig(t, cfgPath); cfg.QUIC {
		t.Fatal("persisted config QUIC after toggle off = true, want false")
	}
	if gotPID := h.DaemonPID(); gotPID != daemonPID {
		t.Fatalf("Host Daemon PID changed after QUIC toggle off: got %d, want %d", gotPID, daemonPID)
	}

	// Wait past the 300ms QUIC dial window and verify SSH subprocess stays alive (no QUIC upgrade).
	time.Sleep(450 * time.Millisecond)
	if shim.Exited() {
		t.Fatal("SSH shim exited unexpectedly after disabling QUIC Acceleration")
	}

	// Toggle QUIC back on via Enter: must immediately reconnect over SSH and live-upgrade to QUIC.
	onOut := len(viewer.Output())
	writePTYBytes(t, viewer, "\r")
	waitForPTYOutputAfter(t, ptyOutputExpect{
		viewer: viewer,
		offset: onOut,
		wants:  []string{"QUIC (e2e-host)", "[ on ]"},
	})
	shim.WaitExited(t, 5*time.Second)
	if cfg := loadSettingsConfig(t, cfgPath); !cfg.QUIC {
		t.Fatal("persisted config QUIC after toggle on = false, want true")
	}
	if gotPID := h.DaemonPID(); gotPID != daemonPID {
		t.Fatalf("Host Daemon PID changed after QUIC toggle on: got %d, want %d", gotPID, daemonPID)
	}

	// Modal is still open after live QUIC refresh: exit directly via Ctrl+\ and verify PTY restore + daemon survival.
	verifyDirectCtrlBackslashExitFromOpenModal(t, ctx, exitVerifyInput{
		viewer:    viewer,
		harness:   h,
		daemonPID: daemonPID,
	})
}
