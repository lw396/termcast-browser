//go:build linux

package e2e

import (
	"context"
	"image"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/lw396/termcast-browser/internal/media"
)

func TestE2EDiagnosticsLocalAndRemoteOverPTY(t *testing.T) {
	t.Run("local_raw", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
		defer cancel()

		site := startDiagnosticsTestSite(t)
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
		waitForPTYContains(t, viewer, "Diagnostics Stream", "⚙")
		waitForKittyDimensions(t, viewer, image.Pt(640, 440))

		// Open Settings Modal via Ctrl+, and verify real non-zero pipeline diagnostics.
		openOff := len(viewer.Output())
		writePTYBytes(t, viewer, "\x1b[44;5u")
		diag := waitForPipelineDiagnostics(t, diagExpect{
			viewer:        viewer,
			offset:        openOff,
			expectedCodec: "raw",
		})
		t.Logf("local_raw pipeline diagnostics: %+v", diag)

		// Closing modal resumes live frame streaming cleanly without corrupting Top Bar.
		closeOff := len(viewer.Output())
		writePTYBytes(t, viewer, "\x1b[27u")
		waitForPTYOutputAfter(t, ptyOutputExpect{
			viewer: viewer,
			offset: closeOff,
			wants:  []string{"\x1b_Ga=T,", "Diagnostics Stream"},
		})

		// Re-open modal and verify direct Ctrl+\ exit restores PTY termios while Host Daemon stays alive.
		reopenOff := len(viewer.Output())
		writePTYBytes(t, viewer, "\x1b[44;5u")
		waitForPTYOutputAfter(t, ptyOutputExpect{
			viewer: viewer,
			offset: reopenOff,
			wants:  []string{"Pipeline"},
		})
		verifyDirectCtrlBackslashExitFromOpenModal(t, ctx, exitVerifyInput{
			viewer:    viewer,
			harness:   h,
			daemonPID: daemonPID,
		})
	})

	t.Run("remote_ssh_vp8", func(t *testing.T) {
		if _, err := media.DiscoverFFmpeg(); err != nil {
			t.Skipf("real ffmpeg unavailable: %v", err)
		}

		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()

		site := startDiagnosticsTestSite(t)
		h := NewHarness(t, testBinaryPath)
		h.StartServeReady(t, ctx, "--quic-addr", "off", "--codec", "vp8", "--initial-url", site.URL)
		daemonPID := waitForDaemonPID(t, h)

		viewer, err := h.StartAttach(ctx, pty.Winsize{Cols: 80, Rows: 24, X: 640, Y: 480}, "--codec", "vp8")
		if err != nil {
			t.Fatalf("StartAttach(vp8) error = %v", err)
		}
		defer viewer.Close()

		waitForRawMode(t, viewer)
		vt := NewVirtualKittyTerminal(viewer, VirtualKittyConfig{SupportSHM: true, SupportFile: true})
		waitForSHMFrameMatching(t, vt, losslessSHMExpect{
			label: "remote animated diagnostics frame over SHM",
			match: func(f CapturedKittyFrame) bool {
				if f.Width != 640 || f.Height != 440 {
					return false
				}
				px := f.SamplePixel(image.Pt(f.Width/2, f.Height/2))
				return px.R < 80 && px.G > 60 && px.B > 120 && px.A == 255
			},
		})

		// Open Settings Modal via Ctrl+, and verify real non-zero remote pipeline diagnostics.
		openOff := len(viewer.Output())
		writePTYBytes(t, viewer, "\x1b[44;5u")
		diag := waitForPipelineDiagnostics(t, diagExpect{
			viewer:        viewer,
			offset:        openOff,
			expectedCodec: "vp8",
		})
		t.Logf("remote_ssh_vp8 pipeline diagnostics: %+v", diag)

		// Closing modal resumes live SHM frame streaming cleanly.
		closeOff := len(viewer.Output())
		writePTYBytes(t, viewer, "\x1b[27u")
		waitForPTYOutputAfter(t, ptyOutputExpect{
			viewer: viewer,
			offset: closeOff,
			wants:  []string{"\x1b_Ga=T,", "Diagnostics Stream"},
		})

		// Re-open modal and verify clean Ctrl+\ shutdown + termios restore + daemon survival.
		reopenOff := len(viewer.Output())
		writePTYBytes(t, viewer, "\x1b[44;5u")
		waitForPTYOutputAfter(t, ptyOutputExpect{
			viewer: viewer,
			offset: reopenOff,
			wants:  []string{"Pipeline"},
		})
		verifyDirectCtrlBackslashExitFromOpenModal(t, ctx, exitVerifyInput{
			viewer:    viewer,
			harness:   h,
			daemonPID: daemonPID,
		})
	})
}
