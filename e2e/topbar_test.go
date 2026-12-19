//go:build linux

package e2e

import (
	"context"
	"fmt"
	"image"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
)

func TestE2ETopBarMultiTabNavigationAndHistoryOverPTY(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
	defer cancel()

	site := NewTopBarTestSite(t)
	h := NewHarness(t, testBinaryPath)

	serveCmd, err := h.StartServe("--initial-url", site.BaseURL+"/red", "--codec", "vp8")
	if err != nil {
		t.Fatalf("StartServe() error = %v", err)
	}
	t.Cleanup(func() {
		h.StopDaemon()
		_ = serveCmd.Wait()
	})
	if err := h.WaitForSocket(ctx, 15*time.Second); err != nil {
		t.Fatalf("WaitForSocket() error = %v", err)
	}
	daemonPID := waitForDaemonPID(t, h)

	viewer, err := h.StartAttach(ctx, pty.Winsize{Cols: 80, Rows: 24, X: 800, Y: 480}, "--codec", "vp8")
	if err != nil {
		t.Fatalf("StartAttach() error = %v", err)
	}
	defer viewer.Close()

	waitForRawMode(t, viewer)
	waitForPTYContains(t, viewer, "\x1b[1;1H", "\x1b[2;1H", "\x1b[3;1H", "Red Home")
	waitForKittyDimensions(t, viewer, image.Pt(800, 440))
	waitForLatestKittyColor(t, viewer, colorMatcher{label: "red initial page", match: isRedPixel})

	verifyTopBarClicksDoNotLeak(t, viewer, site)
	verifyAddressBarNavigateAndHistory(t, viewer, site)
	verifyMultiTabShortcutsAndMouse(t, viewer, site)
	verifyExitFromAddressBarRestoresPTY(t, ctx, exitVerifyInput{
		viewer:    viewer,
		harness:   h,
		daemonPID: daemonPID,
	})
}

func verifyTopBarClicksDoNotLeak(t *testing.T, viewer *PTYProcess, site *TopBarTestSite) {
	t.Helper()
	// Click tab 1 on row 1, address bar on row 2, then cancel edit with Esc.
	writeSGRClick(t, viewer, image.Pt(3, 1))
	writeSGRClick(t, viewer, image.Pt(24, 2))
	if _, err := viewer.Write([]byte("discard\x1b[27u")); err != nil {
		t.Fatalf("Write(cancel address edit) error = %v", err)
	}
	time.Sleep(150 * time.Millisecond)
	if clicks := site.RedClicks(); clicks != 0 {
		t.Fatalf("top bar clicks leaked to underlying page button: clicks = %d", clicks)
	}
}

func verifyAddressBarNavigateAndHistory(t *testing.T, viewer *PTYProcess, site *TopBarTestSite) {
	t.Helper()
	// Ctrl+Shift+L -> navigate with UTF-8 CJK query -> Enter.
	navSeq := "\x1b[108;6u" + site.BaseURL + "/green?q=中文\r"
	if _, err := viewer.Write([]byte(navSeq)); err != nil {
		t.Fatalf("Write(Ctrl+Shift+L nav) error = %v", err)
	}
	waitForPTYContains(t, viewer, "Green #1")
	waitForLatestKittyColor(t, viewer, colorMatcher{label: "green navigated page", match: isGreenPixel})
	if got := site.LastQuery(); got != "中文" {
		t.Fatalf("CJK query received by server = %q, want %q", got, "中文")
	}

	// Click Reload button (col 10, row 2) -> Green #2.
	writeSGRClick(t, viewer, image.Pt(10, 2))
	waitForPTYContains(t, viewer, "Green #2")
	if site.GreenReloads() < 2 {
		t.Fatalf("GreenReloads() = %d, want >= 2", site.GreenReloads())
	}

	// Click Back button (col 2, row 2) -> red page.
	writeSGRClick(t, viewer, image.Pt(2, 2))
	waitForLatestKittyColor(t, viewer, colorMatcher{label: "red after Back", match: isRedPixel})

	// Click Forward button (col 6, row 2) -> green page.
	writeSGRClick(t, viewer, image.Pt(6, 2))
	waitForLatestKittyColor(t, viewer, colorMatcher{label: "green after Forward", match: isGreenPixel})
}

func verifyMultiTabShortcutsAndMouse(t *testing.T, viewer *PTYProcess, site *TopBarTestSite) {
	t.Helper()
	// Ctrl+Shift+T opens a second User Space tab.
	if _, err := viewer.Write([]byte("\x1b[116;6u")); err != nil {
		t.Fatalf("Write(Ctrl+Shift+T) error = %v", err)
	}
	waitForPTYContains(t, viewer, "about:blank")

	// Navigate tab 2 to /blue via address bar.
	if _, err := viewer.Write([]byte("\x1b[108;6u" + site.BaseURL + "/blue\r")); err != nil {
		t.Fatalf("Write(navigate tab 2) error = %v", err)
	}
	waitForPTYContains(t, viewer, "Blue Tab")
	waitForLatestKittyColor(t, viewer, colorMatcher{label: "blue tab 2", match: isBluePixel})

	// Ctrl+Tab cycles back to tab 1 (green).
	if _, err := viewer.Write([]byte("\x1b[9;5u")); err != nil {
		t.Fatalf("Write(Ctrl+Tab) error = %v", err)
	}
	waitForLatestKittyColor(t, viewer, colorMatcher{label: "green tab 1 after Ctrl+Tab", match: isGreenPixel})

	// Click tab 2 on row 1 (per-tab width at 80 cols with 2 tabs is 28 cols; tab 2 starts at col 30).
	writeSGRClick(t, viewer, image.Pt(34, 1))
	waitForLatestKittyColor(t, viewer, colorMatcher{label: "blue tab 2 after mouse click", match: isBluePixel})

	// Ctrl+Shift+W closes tab 2 and returns focus to tab 1 (green).
	if _, err := viewer.Write([]byte("\x1b[119;6u")); err != nil {
		t.Fatalf("Write(Ctrl+Shift+W) error = %v", err)
	}
	waitForLatestKittyColor(t, viewer, colorMatcher{label: "green tab 1 after Ctrl+Shift+W", match: isGreenPixel})
}

type exitVerifyInput struct {
	viewer    *PTYProcess
	harness   *Harness
	daemonPID int
}

func verifyExitFromAddressBarRestoresPTY(t *testing.T, ctx context.Context, in exitVerifyInput) {
	t.Helper()
	// Enter address bar focus and press Ctrl+\ -> must exit cleanly and restore PTY.
	if _, err := in.viewer.Write([]byte("\x1b[108;6u\x1b[92;5u")); err != nil {
		t.Fatalf("Write(Ctrl+Shift+L + Ctrl+\\) error = %v", err)
	}

	waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
	defer waitCancel()
	if err := in.viewer.Wait(waitCtx); err != nil {
		t.Fatalf("viewer exit error = %v, output=%q", err, in.viewer.Output())
	}

	restored, err := ReadPTYTermios(in.viewer)
	if err != nil {
		t.Fatalf("ReadPTYTermios() error = %v", err)
	}
	if !restored.IsCanonicalEcho() {
		t.Fatalf("PTY termios not restored after exit: %+v", restored)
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

func waitForPTYContains(t *testing.T, viewer *PTYProcess, wants ...string) {
	t.Helper()
	waitForCondition(t, 12*time.Second, func() error {
		out := viewer.Output()
		for _, want := range wants {
			if !strings.Contains(out, want) {
				return fmt.Errorf("PTY output missing %q (captured %d bytes)", want, len(out))
			}
		}
		return nil
	})
}

func waitForLatestKittyColor(t *testing.T, viewer *PTYProcess, want colorMatcher) {
	t.Helper()
	waitForCondition(t, 12*time.Second, func() error {
		frames := extractDecodedKittyFrames(viewer.Output())
		if len(frames) == 0 {
			return fmt.Errorf("no Kitty frames decoded yet while waiting for %s", want.label)
		}
		last := frames[len(frames)-1]
		c := samplePixel(last, image.Pt(last.width/2, last.height/2))
		if want.match(c) {
			return nil
		}
		return fmt.Errorf("latest %dx%d frame center=%v does not match %s", last.width, last.height, c, want.label)
	})
}
