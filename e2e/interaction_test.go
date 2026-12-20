//go:build linux

package e2e

import (
	"context"
	"fmt"
	"image"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
)

func TestE2EInteractionResizeAndSafeExitOverPTY(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()

	page := NewInteractionPage(t)
	h := NewHarness(t, testBinaryPath)
	startHarnessServe(t, ctx, h, "--initial-url", page.URL, "--codec", "vp8")
	daemonPID := waitForDaemonPID(t, h)

	viewer, err := h.StartAttach(ctx, pty.Winsize{Cols: 80, Rows: 24, X: 800, Y: 480}, "--codec", "vp8")
	if err != nil {
		t.Fatalf("StartAttach() error = %v", err)
	}
	defer viewer.Close()

	waitForRawMode(t, viewer)
	page.WaitFor(t, 10*time.Second, func(s InteractionState) bool { return s.InnerWidth == 800 && s.InnerHeight == 460 })
	waitForKittyDimensions(t, viewer, image.Pt(800, 460))

	if _, err := viewer.Write([]byte("\x1b[<0;12;5M\x1b[<0;12;5m\x1b[104u\x1b[105u\x1b[99;5u\x1b[27u")); err != nil {
		t.Fatalf("Write(input) error = %v", err)
	}
	page.WaitFor(t, 5*time.Second, func(s InteractionState) bool {
		return s.Clicks >= 1 && s.Text == "hi" && s.CtrlC && s.Escaped
	})

	if err := viewer.Resize(pty.Winsize{Cols: 60, Rows: 20, X: 600, Y: 400}); err != nil {
		t.Fatalf("Resize() error = %v", err)
	}
	page.WaitFor(t, 5*time.Second, func(s InteractionState) bool { return s.InnerWidth == 600 && s.InnerHeight == 380 })
	waitForKittyDimensions(t, viewer, image.Pt(600, 380))

	verifyCtrlBackslashExitAndDaemonSurvival(t, ctx, safeExitCheck{
		h: h, viewer: viewer, page: page, daemonPID: daemonPID,
	})
}

type safeExitCheck struct {
	h         *Harness
	viewer    *PTYProcess
	page      *InteractionPage
	daemonPID int
}

func startHarnessServe(t *testing.T, ctx context.Context, h *Harness, args ...string) {
	t.Helper()
	serveCmd, err := h.StartServe(args...)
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
}

func verifyCtrlBackslashExitAndDaemonSurvival(t *testing.T, ctx context.Context, chk safeExitCheck) {
	t.Helper()
	if _, err := chk.viewer.Write([]byte("\x1b[92;5u")); err != nil {
		t.Fatalf("Write(Ctrl+\\) error = %v", err)
	}
	waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
	defer waitCancel()
	if err := chk.viewer.Wait(waitCtx); err != nil {
		t.Fatalf("viewer exit after Ctrl+\\ error = %v, output=%q", err, chk.viewer.Output())
	}

	restored, err := ReadPTYTermios(chk.viewer)
	if err != nil || !restored.IsCanonicalEcho() {
		t.Fatalf("PTY termios not restored after Ctrl+\\ exit: %+v, err=%v", restored, err)
	}
	out := chk.viewer.Output()
	for _, want := range []string{"\x1b[?1049l", "\x1b[<u", "\x1b[?1006l"} {
		if !strings.Contains(out, want) {
			t.Fatalf("PTY output missing restore sequence %q", want)
		}
	}
	if chk.page.Snapshot().CtrlBackslash {
		t.Fatal("Ctrl+\\ leaked to remote web page")
	}
	if gotPID := chk.h.DaemonPID(); gotPID != chk.daemonPID {
		t.Fatalf("Host Daemon PID changed/exited after Ctrl+\\: got %d, want %d", gotPID, chk.daemonPID)
	}
	if !HasLiveChildProcess(chk.daemonPID) {
		t.Fatalf("Personal Browser child process under Host Daemon %d is no longer alive", chk.daemonPID)
	}
	verifyDaemonAcceptsSession(t, chk.h.SocketPath)
}

func TestE2ESafeExitRestoresPTYOnSIGHUP(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	h := NewHarness(t, testBinaryPath)
	viewer, err := h.StartAttach(ctx, pty.Winsize{Cols: 80, Rows: 24, X: 800, Y: 480})
	if err != nil {
		t.Fatalf("StartAttach() error = %v", err)
	}
	defer viewer.Close()

	daemonPID := waitForDaemonPID(t, h)
	waitForRawMode(t, viewer)

	if err := viewer.Signal(syscall.SIGHUP); err != nil {
		t.Fatalf("Signal(SIGHUP) error = %v", err)
	}

	waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
	defer waitCancel()
	if err := viewer.Wait(waitCtx); err != nil {
		t.Fatalf("viewer exit on SIGHUP error = %v, output=%q", err, viewer.Output())
	}

	restored, err := ReadPTYTermios(viewer)
	if err != nil {
		t.Fatalf("ReadPTYTermios() error = %v", err)
	}
	if !restored.IsCanonicalEcho() {
		t.Fatalf("PTY termios not restored after SIGHUP: %+v", restored)
	}
	if gotPID := h.DaemonPID(); gotPID != daemonPID {
		t.Fatalf("Host Daemon PID changed after SIGHUP: got %d, want %d", gotPID, daemonPID)
	}
}

func waitForRawMode(t *testing.T, viewer *PTYProcess) {
	t.Helper()
	waitForCondition(t, 5*time.Second, func() error {
		ios, err := ReadPTYTermios(viewer)
		if err != nil {
			return err
		}
		if !ios.IsRaw() {
			return fmt.Errorf("waiting for PTY raw mode, got lflag=%#x", ios.Lflag)
		}
		return nil
	})
}

func waitForKittyDimensions(t *testing.T, viewer *PTYProcess, want image.Point) {
	t.Helper()
	waitForCondition(t, 10*time.Second, func() error {
		frames := extractDecodedKittyFrames(viewer.Output())
		for _, f := range frames {
			if f.width == want.X && f.height == want.Y {
				return nil
			}
		}
		return fmt.Errorf("no Kitty frame matching %dx%d yet (%d frames decoded)", want.X, want.Y, len(frames))
	})
}
