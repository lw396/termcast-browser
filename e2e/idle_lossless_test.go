//go:build linux

package e2e

import (
	"context"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/lw396/termcast-browser/internal/media"
)

func TestE2ERemoteIdleLosslessPNGPixelExactSHMAndSupersedeOverPTY(t *testing.T) {
	if _, err := media.DiscoverFFmpeg(); err != nil {
		t.Skipf("real ffmpeg unavailable: %v", err)
	}

	for _, codec := range []string{"h264", "vp8"} {
		t.Run(codec, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
			defer cancel()

			site := startIdleLosslessTestSite(t)
			h := NewHarness(t, testBinaryPath)
			h.StartServeReady(t, ctx, "--quic-addr", "off", "--codec", codec, "--initial-url", site.URL+"/page1")

			viewer, err := h.StartAttach(ctx, pty.Winsize{Cols: 80, Rows: 24, X: 640, Y: 480}, "--codec", codec)
			if err != nil {
				t.Fatalf("StartAttach(%s) error = %v", codec, err)
			}
			defer viewer.Close()

			waitForRawMode(t, viewer)
			vt := NewVirtualKittyTerminal(viewer, VirtualKittyConfig{SupportSHM: true, SupportFile: true})

			// 1. After page 1 settles, SHM RGBA pixels match exact lossless RGB and 1px stripe values.
			waitForSHMFrameMatching(t, vt, losslessSHMExpect{
				label: "page1 exact lossless RGB and 1px stripes",
				match: matchesLosslessPage1SHM,
			})

			// 2. Navigating to page 2 supersedes the settled page 1 frame with exact lossless page 2 pixels.
			if _, err := viewer.Write([]byte("\x1b[108;6u" + site.URL + "/page2\r")); err != nil {
				t.Fatalf("Write(navigate page2) error = %v", err)
			}
			waitForPTYContains(t, viewer, "Lossless Page 2")
			waitForSHMFrameMatching(t, vt, losslessSHMExpect{
				label: "page2 exact lossless RGB after navigate",
				match: matchesLosslessPage2SHM,
			})

			// 3. Opening a second tab and switching back supersedes settled frames cleanly across tabs.
			if _, err := viewer.Write([]byte("\x1b[116;6u")); err != nil {
				t.Fatalf("Write(Ctrl+Shift+T) error = %v", err)
			}
			waitForPTYContains(t, viewer, "New Tab")
			if _, err := viewer.Write([]byte("\x1b[108;6u" + site.URL + "/page3\r")); err != nil {
				t.Fatalf("Write(navigate page3) error = %v", err)
			}
			waitForPTYContains(t, viewer, "Lossless Tab 2")
			waitForSHMFrameMatching(t, vt, losslessSHMExpect{
				label: "tab2 exact lossless teal",
				match: matchesLosslessPage3SHM,
			})

			if _, err := viewer.Write([]byte("\x1b[9;5u")); err != nil {
				t.Fatalf("Write(Ctrl+Tab) error = %v", err)
			}
			waitForSHMFrameMatching(t, vt, losslessSHMExpect{
				label: "tab1 exact lossless page2 after tab switch",
				match: matchesLosslessPage2SHM,
			})
		})
	}
}
