//go:build linux

package e2e

import (
	"context"
	"image"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
)

func TestE2EStreamStabilityContinuousAnimationResizeScrollAndCleanExitOverPTY(t *testing.T) {
	realFFmpeg, err := media.DiscoverFFmpeg()
	if err != nil {
		t.Skipf("real ffmpeg unavailable: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 55*time.Second)
	defer cancel()

	page := startAnimatedScrollPage(t)
	h := NewHarness(t, testBinaryPath)
	shim := writeCountingFFmpegShim(t, realFFmpeg)
	serveEnv := envWithPrependedPath(h.Env(), shim.BinDir)

	h.startServeWithEnv(t, ctx, serveWithEnvOptions{
		env: serveEnv,
		args: []string{
			"--hwaccel", "off",
			"--quic-addr", "off",
			"--codec", "h264",
			"--initial-url", page.URL,
		},
	})
	daemonPID := waitForDaemonPID(t, h)

	viewer, err := h.StartAttach(ctx, pty.Winsize{Cols: 80, Rows: 24, X: 640, Y: 480}, "--codec", "h264")
	if err != nil {
		t.Fatalf("StartAttach() error = %v", err)
	}
	defer viewer.Close()

	viewerPID := viewer.PID()
	waitForRawMode(t, viewer)
	vt := NewVirtualKittyTerminal(viewer, VirtualKittyConfig{SupportSHM: true, SupportFile: true})

	// 1. Continuous animation streams uninterrupted to POSIX SHM (t=s) at 640x440.
	waitForAnimatedSHMPhases(t, vt, animatedSHMExpect{size: image.Pt(640, 440), minPhases: 2})

	// 2. Drive continuous scrolling while animation runs.
	for range 6 {
		if _, err := viewer.Write([]byte("\x1b[<65;40;12M")); err != nil {
			t.Fatalf("Write(wheel down) error = %v", err)
		}
		time.Sleep(60 * time.Millisecond)
		if err := vt.Step(); err != nil {
			t.Fatalf("vt.Step() during scroll error = %v", err)
		}
	}
	waitForCondition(t, 8*time.Second, func() error {
		if err := vt.Step(); err != nil {
			return err
		}
		if page.MaxScrollY() > 0 {
			return nil
		}
		return context.DeadlineExceeded
	})
	waitForAnimatedSHMPhases(t, vt, animatedSHMExpect{size: image.Pt(640, 440), minPhases: 2})

	// 3. Resize viewport twice and verify continuous SHM delivery without wedging the encoder.
	if err := viewer.Resize(pty.Winsize{Cols: 100, Rows: 28, X: 800, Y: 560}); err != nil {
		t.Fatalf("Resize(800x560) error = %v", err)
	}
	waitForAnimatedSHMPhases(t, vt, animatedSHMExpect{size: image.Pt(800, 520), minPhases: 2})

	if err := viewer.Resize(pty.Winsize{Cols: 80, Rows: 24, X: 640, Y: 480}); err != nil {
		t.Fatalf("Resize(640x480) error = %v", err)
	}
	waitForAnimatedSHMPhases(t, vt, animatedSHMExpect{size: image.Pt(640, 440), minPhases: 2})

	// 4. Verify bounded encoder subprocess spawns (no runaway restart storm).
	spawns := countEncoderSpawns(shim.ReadLog(t))
	if spawns == 0 || spawns > 8 {
		t.Fatalf("encoder spawns during animation+scroll+2 resizes = %d, want in [1, 8]\nlog:\n%s",
			spawns, shim.ReadLog(t))
	}

	// 5. Verify clean Ctrl+\ exit, termios restore, SHM cleanup, and Host Daemon survival.
	verifyStabilityCleanExit(t, ctx, stabilityExitCheck{
		h:         h,
		viewer:    viewer,
		viewerPID: viewerPID,
		daemonPID: daemonPID,
	})
}

func TestE2EStreamStabilityBurstyPLICoalescingAndRecovery(t *testing.T) {
	realFFmpeg, err := media.DiscoverFFmpeg()
	if err != nil {
		t.Skipf("real ffmpeg unavailable: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()

	page := startAnimatedScrollPage(t)
	h := NewHarness(t, testBinaryPath)
	shim := writeCountingFFmpegShim(t, realFFmpeg)
	serveEnv := envWithPrependedPath(h.Env(), shim.BinDir)

	h.startServeWithEnv(t, ctx, serveWithEnvOptions{
		env: serveEnv,
		args: []string{
			"--hwaccel", "off",
			"--quic-addr", "off",
			"--codec", "h264",
			"--initial-url", page.URL,
		},
	})

	sess := dialE2EH264Session(t, ctx, h.SocketPath)
	defer sess.Close()

	dec1, err := media.NewFFmpegDecoder(media.DecoderConfig{Codec: media.CodecH264, FFmpegBin: realFFmpeg})
	if err != nil {
		t.Fatalf("NewFFmpegDecoder(1) error = %v", err)
	}
	defer dec1.Close()

	// Wait for active H.264 stream and let the initial-keyframe suppression window elapse.
	waitForDecodedH264Frame(t, ctx, sess, dec1)
	time.Sleep(220 * time.Millisecond)
	beforeSpawns := countEncoderSpawns(shim.ReadLog(t))

	// Send a 90ms burst of 6 PLIs while swapping to a fresh decoder.
	dec2, err := media.NewFFmpegDecoder(media.DecoderConfig{Codec: media.CodecH264, FFmpegBin: realFFmpeg})
	if err != nil {
		t.Fatalf("NewFFmpegDecoder(2) error = %v", err)
	}
	defer dec2.Close()

	for range 6 {
		if err := sess.SendControl(ctx, protocol.ControlMessage{
			Type:            protocol.MessageTypeRequestKeyFrame,
			RequestKeyFrame: &protocol.KeyFrameRequest{Reason: "burst_pli"},
		}); err != nil {
			t.Fatalf("SendControl(request_keyframe) error = %v", err)
		}
		time.Sleep(15 * time.Millisecond)
	}

	frame := waitForDecodedH264Frame(t, ctx, sess, dec2)
	if frame.Width != 320 || frame.Height != 240 {
		t.Fatalf("recovered PLI frame size = %dx%d, want 320x240", frame.Width, frame.Height)
	}

	// Give the daemon a brief moment to settle, then confirm the 90ms PLI burst triggered at most 1 restart.
	time.Sleep(300 * time.Millisecond)
	afterSpawns := countEncoderSpawns(shim.ReadLog(t))
	delta := afterSpawns - beforeSpawns
	if delta > 1 {
		t.Fatalf("6 bursty PLIs caused %d encoder restarts (before=%d after=%d), want <= 1\nlog:\n%s",
			delta, beforeSpawns, afterSpawns, shim.ReadLog(t))
	}
}

type stabilityExitCheck struct {
	h         *Harness
	viewer    *PTYProcess
	viewerPID int
	daemonPID int
}

func verifyStabilityCleanExit(t *testing.T, ctx context.Context, chk stabilityExitCheck) {
	t.Helper()
	if _, err := chk.viewer.Write([]byte("\x1b[92;5u")); err != nil {
		t.Fatalf("Write(Ctrl+\\) error = %v", err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := chk.viewer.Wait(waitCtx); err != nil {
		t.Fatalf("viewer exit after Ctrl+\\ error = %v", err)
	}

	restored, err := ReadPTYTermios(chk.viewer)
	if err != nil || !restored.IsCanonicalEcho() {
		t.Fatalf("PTY termios not restored after Ctrl+\\: %+v, err=%v", restored, err)
	}
	out := chk.viewer.Output()
	for _, seq := range []string{"\x1b[?1049l", "\x1b[<u", "\x1b[?1006l"} {
		if !strings.Contains(out, seq) {
			t.Fatalf("PTY output missing restore sequence %q", seq)
		}
	}
	leaked, err := HasLeakedSHMForPID(chk.viewerPID)
	if err != nil {
		t.Fatalf("HasLeakedSHMForPID() error = %v", err)
	}
	if len(leaked) > 0 {
		t.Fatalf("leaked POSIX SHM files for viewer PID %d: %v", chk.viewerPID, leaked)
	}
	if got := chk.h.DaemonPID(); got != chk.daemonPID {
		t.Fatalf("Host Daemon PID = %d, want %d (must stay alive)", got, chk.daemonPID)
	}
	if !HasLiveChildProcess(chk.daemonPID) {
		t.Fatalf("Personal Browser child under Host Daemon %d is not alive", chk.daemonPID)
	}
	verifyDaemonAcceptsSession(t, chk.h.SocketPath)
}
