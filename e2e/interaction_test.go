//go:build linux

package e2e

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"net/http"
	"net/http/httptest"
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
	h.StartServeReady(t, ctx, "--initial-url", page.URL, "--codec", "vp8")
	daemonPID := waitForDaemonPID(t, h)

	viewer, err := h.StartAttach(ctx, pty.Winsize{Cols: 80, Rows: 24, X: 800, Y: 480}, "--codec", "vp8")
	if err != nil {
		t.Fatalf("StartAttach() error = %v", err)
	}
	defer viewer.Close()

	waitForRawMode(t, viewer)
	page.WaitFor(t, 10*time.Second, func(s InteractionState) bool { return s.InnerWidth == 800 && s.InnerHeight == 440 })
	waitForKittyDimensions(t, viewer, image.Pt(800, 440))

	if _, err := viewer.Write([]byte("\x1b[<0;12;5M\x1b[<0;12;5m\x1b[104u\x1b[105u\x1b[99;5u\x1b[27u")); err != nil {
		t.Fatalf("Write(input) error = %v", err)
	}
	page.WaitFor(t, 5*time.Second, func(s InteractionState) bool {
		return s.Clicks >= 1 && s.Text == "hi" && s.CtrlC && s.Escaped
	})

	if err := viewer.Resize(pty.Winsize{Cols: 60, Rows: 20, X: 600, Y: 400}); err != nil {
		t.Fatalf("Resize() error = %v", err)
	}
	page.WaitFor(t, 5*time.Second, func(s InteractionState) bool { return s.InnerWidth == 600 && s.InnerHeight == 360 })
	waitForKittyDimensions(t, viewer, image.Pt(600, 360))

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
		frames := ExtractInlineKittyFrames(viewer.Output())
		for _, f := range frames {
			if f.Width == want.X && f.Height == want.Y {
				return nil
			}
		}
		return fmt.Errorf("no Kitty frame matching %dx%d yet (%d frames decoded)", want.X, want.Y, len(frames))
	})
}

func TestE2ETargetBlankFocusesNewUserSpaceTab(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.URL.Path == "/blank" {
			_, _ = w.Write([]byte(`<!doctype html><html><body style="margin:0;background:#10d030"><div style="width:100vw;height:100vh;background:#10d030"></div></body></html>`))
			return
		}
		_, _ = w.Write([]byte(`<!doctype html><html><body style="margin:0;background:#cc2222"><a href="/blank" target="_blank" style="display:block;width:100vw;height:100vh;background:#cc2222">Open</a></body></html>`))
	}))
	defer srv.Close()

	h := NewHarness(t, testBinaryPath)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	h.StartServeReady(t, ctx, "--initial-url", srv.URL)

	viewer, err := h.StartAttach(ctx, pty.Winsize{Cols: 100, Rows: 32, X: 1000, Y: 640})
	if err != nil {
		t.Fatalf("StartAttach() error = %v", err)
	}
	defer func() { _ = viewer.Close() }()

	vt := NewVirtualKittyTerminal(viewer, VirtualKittyConfig{SupportSHM: true})
	waitForCondition(t, 10*time.Second, func() error {
		_ = vt.Step()
		if len(vt.Frames) == 0 {
			return fmt.Errorf("no initial frame")
		}
		return nil
	})

	writePTYBytes(t, viewer, "\x1b[<0;30;15M\x1b[<0;30;15m")
	waitForCondition(t, 6*time.Second, func() error {
		_ = vt.Step()
		last := vt.Frames[len(vt.Frames)-1]
		px := sampleFrameCenter(last)
		if px.G < 150 || px.R > 80 {
			return fmt.Errorf("canvas did not follow target=_blank tab (center=%v, frames=%d)", px, len(vt.Frames))
		}
		return nil
	})
}

func TestE2EBusyRendererDoesNotBlockTabSwitch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.URL.Path == "/fast" {
			_, _ = w.Write([]byte(`<!doctype html><html><body style="margin:0;background:#10d030"><div style="width:100vw;height:100vh;background:#10d030"></div></body></html>`))
			return
		}
		_, _ = w.Write([]byte(`<!doctype html><html><body style="margin:0;background:#cc2222"><button style="width:100vw;height:100vh;background:#cc2222" onclick="const e=Date.now()+4000;while(Date.now()<e){}">Busy</button></body></html>`))
	}))
	defer srv.Close()

	h := NewHarness(t, testBinaryPath)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	h.StartServeReady(t, ctx, "--initial-url", srv.URL)

	viewer, err := h.StartAttach(ctx, pty.Winsize{Cols: 100, Rows: 32, X: 1000, Y: 640})
	if err != nil {
		t.Fatalf("StartAttach() error = %v", err)
	}
	defer func() { _ = viewer.Close() }()

	vt := NewVirtualKittyTerminal(viewer, VirtualKittyConfig{SupportSHM: true})
	waitForCondition(t, 10*time.Second, func() error {
		_ = vt.Step()
		if len(vt.Frames) == 0 {
			return fmt.Errorf("no initial frame")
		}
		return nil
	})

	writePTYBytes(t, viewer, "\x1b[116;6u")
	time.Sleep(250 * time.Millisecond)
	writePTYBytes(t, viewer, "\x1b[108;6u")
	writePTYBytes(t, viewer, srv.URL+"/fast\r")
	waitForCondition(t, 6*time.Second, func() error {
		_ = vt.Step()
		px := sampleFrameCenter(vt.Frames[len(vt.Frames)-1])
		if px.G < 150 {
			return fmt.Errorf("fast tab not green yet: %v", px)
		}
		return nil
	})

	writePTYBytes(t, viewer, "\x1b[9;5u")
	waitForCondition(t, 6*time.Second, func() error {
		_ = vt.Step()
		px := sampleFrameCenter(vt.Frames[len(vt.Frames)-1])
		if px.R < 150 {
			return fmt.Errorf("busy tab not red yet: %v", px)
		}
		return nil
	})

	// Click 4s-blocking button, then immediately switch back to the green tab.
	writePTYBytes(t, viewer, "\x1b[<0;30;15M\x1b[<0;30;15m")
	time.Sleep(150 * time.Millisecond)
	writePTYBytes(t, viewer, "\x1b[9;5u")

	waitForCondition(t, 2*time.Second, func() error {
		_ = vt.Step()
		px := sampleFrameCenter(vt.Frames[len(vt.Frames)-1])
		if px.G < 150 || px.R > 80 {
			return fmt.Errorf("tab switch blocked by busy renderer (center=%v)", px)
		}
		return nil
	})
}

func sampleFrameCenter(f CapturedKittyFrame) color.RGBA {
	if f.Width <= 0 || f.Height <= 0 || len(f.RGBA) < f.Width*f.Height*4 {
		return color.RGBA{}
	}
	off := ((f.Height/2)*f.Width + f.Width/2) * 4
	return color.RGBA{R: f.RGBA[off], G: f.RGBA[off+1], B: f.RGBA[off+2], A: f.RGBA[off+3]}
}
