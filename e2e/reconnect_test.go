//go:build linux

package e2e

import (
	"context"
	"fmt"
	"image"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
)

func TestE2EUnexpectedSSHDisconnectAutoReconnectsAndRestoresFocusedPageOverPTY(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	pageASrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>Page Alpha</title></head><body style="margin:0;background:#902020;"></body></html>`))
	}))
	defer pageASrv.Close()
	pageB := NewInteractionPage(t)

	h := NewHarness(t, testBinaryPath)
	h.StartServeReady(t, ctx, "--quic-addr", "off", "--initial-url", pageASrv.URL, "--codec", "vp8")
	daemonPID := waitForDaemonPID(t, h)

	shim := WriteControllableSSHShim(t, h.TempDir)
	viewer, err := h.StartAttachWithSSHBin(t, AttachSSHOptions{
		SSHBin:    shim.BinPath,
		Size:      pty.Winsize{Cols: 80, Rows: 24, X: 800, Y: 480},
		ExtraArgs: []string{"--codec", "vp8"},
	})
	if err != nil {
		t.Fatalf("StartAttachWithSSHBin() error = %v", err)
	}
	defer viewer.Close()

	waitForRawMode(t, viewer)
	waitForOutputSubstring(t, viewer, 0, "Page Alpha")
	shim.WaitForInvocationCount(t, 1, 5*time.Second)

	// Open second tab and navigate it to pageB so pageB becomes the Focused Page.
	if _, err := viewer.Write([]byte("\x1b[116;6u")); err != nil {
		t.Fatalf("Write(Ctrl+Shift+T) error = %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	if _, err := viewer.Write([]byte("\x1b[108;6u" + pageB.URL + "\r")); err != nil {
		t.Fatalf("Write(navigate pageB) error = %v", err)
	}
	pageB.WaitFor(t, 10*time.Second, func(s InteractionState) bool { return s.InnerWidth == 800 && s.InnerHeight == 440 })

	if _, err := viewer.Write([]byte("\x1b[<0;12;5M\x1b[<0;12;5m")); err != nil {
		t.Fatalf("Write(initial click on pageB) error = %v", err)
	}
	pageB.WaitFor(t, 5*time.Second, func(s InteractionState) bool { return s.Clicks >= 1 })

	// 1. Forcibly kill SSH transport: Viewer must stay alive, show Reconnecting, auto-reconnect, and restore Focused Page (pageB).
	beforeKill := len(viewer.Output())
	shim.KillLatest(t)

	waitForOutputSubstring(t, viewer, beforeKill, "Reconnecting")
	if strings.Contains(viewer.Output(), "\x1b[?1049l") {
		t.Fatal("viewer exited alt-screen on unexpected SSH disconnect")
	}
	shim.WaitForInvocationCount(t, 2, 10*time.Second)
	waitForKittyFrameAfterOffset(t, viewer, beforeKill)

	if _, err := viewer.Write([]byte("\x1b[<0;12;5M\x1b[<0;12;5m\x1b[111u\x1b[107u")); err != nil {
		t.Fatalf("Write(click+type after reconnect) error = %v", err)
	}
	pageB.WaitFor(t, 10*time.Second, func(s InteractionState) bool { return s.Clicks >= 2 && s.Text == "ok" })

	// 2. Press 'r' during backoff to retry immediately.
	if err := shim.SetFail(true); err != nil {
		t.Fatalf("SetFail(true) error = %v", err)
	}
	beforeRetryTest := len(viewer.Output())
	shim.KillLatest(t)
	waitForOutputSubstring(t, viewer, beforeRetryTest, "Reconnecting in 2s")

	if err := shim.SetFail(false); err != nil {
		t.Fatalf("SetFail(false) error = %v", err)
	}
	retryStart := time.Now()
	if _, err := viewer.Write([]byte("\x1b[114u")); err != nil {
		t.Fatalf("Write('r') error = %v", err)
	}
	shim.WaitForInvocationCount(t, 3, 2*time.Second)
	if elapsed := time.Since(retryStart); elapsed > 1800*time.Millisecond {
		t.Fatalf("immediate retry with 'r' took %s, expected fast reconnect", elapsed)
	}
	waitForKittyFrameAfterOffset(t, viewer, beforeRetryTest)

	// 3. Press Ctrl+Q during backoff to exit cleanly and restore PTY termios.
	if err := shim.SetFail(true); err != nil {
		t.Fatalf("SetFail(true) error = %v", err)
	}
	beforeCancel := len(viewer.Output())
	shim.KillLatest(t)
	waitForOutputSubstring(t, viewer, beforeCancel, "Reconnecting")

	if _, err := viewer.Write([]byte("\x1b[113;5u")); err != nil {
		t.Fatalf("Write(Ctrl+Q during backoff) error = %v", err)
	}
	waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
	defer waitCancel()
	if err := viewer.Wait(waitCtx); err != nil {
		t.Fatalf("viewer exit after Ctrl+Q during backoff error = %v", err)
	}
	restored, err := ReadPTYTermios(viewer)
	if err != nil || !restored.IsCanonicalEcho() {
		t.Fatalf("PTY termios not restored after Ctrl+Q during backoff: %+v, err=%v", restored, err)
	}
	if !strings.Contains(viewer.Output(), "\x1b[?1049l") {
		t.Fatal("PTY output missing alt-screen restore sequence after Ctrl+Q")
	}
	if gotPID := h.DaemonPID(); gotPID != daemonPID {
		t.Fatalf("Host Daemon PID changed = %d, want %d", gotPID, daemonPID)
	}
}

func TestE2EUnexpectedQUICDisconnectAutoReconnectsAndReupgradesOverPTY(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	page := NewInteractionPage(t)
	h := NewHarness(t, testBinaryPath)

	serveCmd1, err := h.StartServe("--quic-addr", "127.0.0.1:0", "--initial-url", page.URL, "--codec", "vp8")
	if err != nil {
		t.Fatalf("StartServe(1) error = %v", err)
	}
	if err := h.WaitForSocket(ctx, 15*time.Second); err != nil {
		t.Fatalf("WaitForSocket(1) error = %v", err)
	}

	shim := WriteControllableSSHShim(t, h.TempDir)
	viewer, err := h.StartAttachWithSSHBin(t, AttachSSHOptions{
		SSHBin:    shim.BinPath,
		Size:      pty.Winsize{Cols: 80, Rows: 24, X: 800, Y: 480},
		ExtraArgs: []string{"--codec", "vp8"},
	})
	if err != nil {
		t.Fatalf("StartAttachWithSSHBin() error = %v", err)
	}
	defer viewer.Close()

	waitForRawMode(t, viewer)
	waitForKittyDimensions(t, viewer, image.Pt(800, 440))
	// First SSH shim exits once QUIC hot-upgrade succeeds.
	shim.WaitForExitCount(t, 1, 5*time.Second)

	if _, err := viewer.Write([]byte("\x1b[<0;12;5M\x1b[<0;12;5m")); err != nil {
		t.Fatalf("Write(click over QUIC) error = %v", err)
	}
	page.WaitFor(t, 5*time.Second, func(s InteractionState) bool { return s.Clicks >= 1 })

	// Stop the Host Daemon (clean shutdown, NOT preemption) so the QUIC transport drops immediately,
	// then restart the Host Daemon on the same socket & profile.
	beforeDrop := len(viewer.Output())
	h.StopDaemon()
	_ = serveCmd1.Wait()

	waitForOutputSubstring(t, viewer, beforeDrop, "Reconnecting")
	if strings.Contains(viewer.Output(), "\x1b[?1049l") {
		t.Fatal("viewer exited alt-screen when QUIC transport dropped")
	}

	page2 := NewInteractionPage(t)
	h.StartServeReady(t, ctx, "--quic-addr", "127.0.0.1:0", "--initial-url", page2.URL, "--codec", "vp8")

	// Viewer must auto-reconnect over SSH and hot-upgrade back to QUIC (second SSH shim exits).
	shim.WaitForInvocationCount(t, 2, 10*time.Second)
	shim.WaitForExitCount(t, 2, 10*time.Second)
	waitForKittyFrameAfterOffset(t, viewer, beforeDrop)

	if _, err := viewer.Write([]byte("\x1b[<0;12;5M\x1b[<0;12;5m\x1b[111u\x1b[107u")); err != nil {
		t.Fatalf("Write(click+type after QUIC reconnect) error = %v", err)
	}
	page2.WaitFor(t, 10*time.Second, func(s InteractionState) bool { return s.Clicks >= 1 && s.Text == "ok" })

	if _, err := viewer.Write([]byte("\x1b[113;5u")); err != nil {
		t.Fatalf("Write(Ctrl+Q) error = %v", err)
	}
	waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
	defer waitCancel()
	if err := viewer.Wait(waitCtx); err != nil {
		t.Fatalf("viewer exit error = %v", err)
	}
	restored, err := ReadPTYTermios(viewer)
	if err != nil || !restored.IsCanonicalEcho() {
		t.Fatalf("PTY termios not restored: %+v, err=%v", restored, err)
	}
}

func TestE2EPreemptionExitsFirstViewerCleanlyWithoutReconnectLoopOverPTY(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	page := NewInteractionPage(t)
	h := NewHarness(t, testBinaryPath)
	h.StartServeReady(t, ctx, "--quic-addr", "127.0.0.1:0", "--initial-url", page.URL, "--codec", "vp8")

	shim1 := WriteControllableSSHShim(t, t.TempDir())
	viewer1, err := h.StartAttachWithSSHBin(t, AttachSSHOptions{
		SSHBin:    shim1.BinPath,
		Size:      pty.Winsize{Cols: 80, Rows: 24, X: 800, Y: 480},
		ExtraArgs: []string{"--codec", "vp8"},
	})
	if err != nil {
		t.Fatalf("StartAttachWithSSHBin(viewer1) error = %v", err)
	}
	defer viewer1.Close()

	waitForRawMode(t, viewer1)
	waitForKittyDimensions(t, viewer1, image.Pt(800, 440))
	shim1.WaitForExitCount(t, 1, 5*time.Second) // viewer1 upgraded to QUIC

	// Start viewer2 to preempt viewer1.
	shim2 := WriteControllableSSHShim(t, t.TempDir())
	viewer2, err := h.StartAttachWithSSHBin(t, AttachSSHOptions{
		SSHBin:    shim2.BinPath,
		Size:      pty.Winsize{Cols: 80, Rows: 24, X: 800, Y: 480},
		ExtraArgs: []string{"--codec", "vp8"},
	})
	if err != nil {
		t.Fatalf("StartAttachWithSSHBin(viewer2) error = %v", err)
	}
	defer viewer2.Close()

	// Viewer 1 must receive session_preempted, exit cleanly, restore termios, and NEVER reconnect.
	preemptCtx, preemptCancel := context.WithTimeout(ctx, 5*time.Second)
	defer preemptCancel()
	if err := viewer1.Wait(preemptCtx); err != nil {
		t.Fatalf("viewer1 exit after preemption error = %v, output=%q", err, viewer1.Output())
	}
	restored1, err := ReadPTYTermios(viewer1)
	if err != nil || !restored1.IsCanonicalEcho() {
		t.Fatalf("viewer1 PTY termios not restored after preemption: %+v, err=%v", restored1, err)
	}
	if !strings.Contains(viewer1.Output(), "\x1b[?1049l") {
		t.Fatal("viewer1 missing alt-screen restore sequence after preemption")
	}
	if got := len(shim1.PIDs()); got != 1 {
		t.Fatalf("viewer1 SSH shim invocations = %d, want 1 (must not reconnect)", got)
	}

	// Viewer 2 must stay stably connected past the 1s/2s backoff windows with working interaction.
	waitForRawMode(t, viewer2)
	waitForKittyDimensions(t, viewer2, image.Pt(800, 440))
	time.Sleep(2200 * time.Millisecond)

	if strings.Contains(viewer2.Output(), "Reconnecting") {
		t.Fatalf("viewer2 unexpectedly entered reconnect state: %q", viewer2.Output())
	}
	if _, err := viewer2.Write([]byte("\x1b[<0;12;5M\x1b[<0;12;5m")); err != nil {
		t.Fatalf("Write(click on viewer2) error = %v", err)
	}
	page.WaitFor(t, 5*time.Second, func(s InteractionState) bool { return s.Clicks >= 1 })

	if _, err := viewer2.Write([]byte("\x1b[113;5u")); err != nil {
		t.Fatalf("Write(Ctrl+Q on viewer2) error = %v", err)
	}
	waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
	defer waitCancel()
	if err := viewer2.Wait(waitCtx); err != nil {
		t.Fatalf("viewer2 exit error = %v", err)
	}
}

func waitForOutputSubstring(t *testing.T, viewer *PTYProcess, offset int, substr string) {
	t.Helper()
	waitForCondition(t, 10*time.Second, func() error {
		out := viewer.Output()
		if offset <= len(out) && strings.Contains(out[offset:], substr) {
			return nil
		}
		return fmt.Errorf("PTY output after offset %d missing %q (total %d bytes)", offset, substr, len(out))
	})
}

func waitForKittyFrameAfterOffset(t *testing.T, viewer *PTYProcess, offset int) {
	t.Helper()
	waitForCondition(t, 15*time.Second, func() error {
		out := viewer.Output()
		if offset > len(out) {
			return fmt.Errorf("offset %d > output len %d", offset, len(out))
		}
		frames := ExtractInlineKittyFrames(out[offset:])
		if len(frames) == 0 {
			return fmt.Errorf("no new Kitty frame decoded after offset %d (tail %d bytes)", offset, len(out)-offset)
		}
		return nil
	})
}
