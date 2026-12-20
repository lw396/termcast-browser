//go:build linux

package e2e

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"os"
	"testing"
	"time"

	"github.com/creack/pty"
)

func TestE2ELocalModeNoSSHNoFFmpegOverPTY(t *testing.T) {
	if _, err := os.Stat("/dev/shm"); err != nil {
		t.Skip("/dev/shm unavailable on this platform")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	splitSrv := startSplitColorServer(t)
	page := NewInteractionPage(t)
	local := NewLocalIsolatedEnv(t, testBinaryPath, "")

	viewer, err := local.StartLocalPTY(ctx, pty.Winsize{Cols: 80, Rows: 24, X: 800, Y: 480})
	if err != nil {
		t.Fatalf("StartLocalPTY(zero args) error = %v", err)
	}
	defer viewer.Close()
	viewerPID := viewer.PID()

	vt := NewVirtualKittyTerminal(viewer, VirtualKittyConfig{SupportSHM: true, SupportFile: true})
	waitForAnySHMFrame(t, vt)
	waitForRawMode(t, viewer)
	daemonPID := waitForDaemonPID(t, local.Harness)
	local.AssertSSHNotInvoked(t)

	session := localPTYSession{viewer: viewer, vt: vt}
	matched := navigateAndVerifyLocalSHM(t, session, splitSrv.URL)
	exerciseLocalInteractionTabsAndResize(t, session, localFlowTargets{
		interaction: page,
		greenURL:    splitSrv.URL + "/green",
	})

	verifyCtrlBackslashExitAndDaemonSurvival(t, ctx, safeExitCheck{
		h:         local.Harness,
		viewer:    viewer,
		page:      page,
		daemonPID: daemonPID,
	})
	assertCleanResourcesAfterExit(t, viewerPID, matched)
	local.AssertSSHNotInvoked(t)

	verifyHostlessAttachReusesDaemon(t, ctx, local, daemonPID)
}

type localPTYSession struct {
	viewer *PTYProcess
	vt     *VirtualKittyTerminal
}

type localFlowTargets struct {
	interaction *InteractionPage
	greenURL    string
}

type shmFrameExpect struct {
	desc  string
	match func(CapturedKittyFrame) bool
}

func navigateAndVerifyLocalSHM(t *testing.T, s localPTYSession, splitURL string) CapturedKittyFrame {
	t.Helper()
	writePTYBytes(t, s.viewer, "\x1b[108;6u"+splitURL+"\r")
	waitForPTYContains(t, s.viewer, "Local Split")
	matched := waitForMatchedKittyModeFrame(t, s.vt, "s")

	wantLeft := color.RGBA{R: 0xe0, G: 0x20, B: 0x20, A: 0xff}
	wantRight := color.RGBA{R: 0x20, G: 0x40, B: 0xe0, A: 0xff}
	gotLeft := matched.SamplePixel(image.Pt(matched.Width/4, matched.Height/2))
	gotRight := matched.SamplePixel(image.Pt((matched.Width*3)/4, matched.Height/2))
	if gotLeft != wantLeft || gotRight != wantRight {
		t.Fatalf("raw local SHM pixels not lossless: left=%v right=%v, want left=%v right=%v", gotLeft, gotRight, wantLeft, wantRight)
	}
	return matched
}

func exerciseLocalInteractionTabsAndResize(t *testing.T, s localPTYSession, targets localFlowTargets) {
	t.Helper()
	writePTYBytes(t, s.viewer, "\x1b[108;6u"+targets.interaction.URL+"\r")
	targets.interaction.WaitFor(t, 10*time.Second, func(st InteractionState) bool {
		return st.InnerWidth == 800 && st.InnerHeight == 440
	})

	writePTYBytes(t, s.viewer, "\x1b[<0;12;5M\x1b[<0;12;5m\x1b[104u\x1b[105u")
	targets.interaction.WaitFor(t, 5*time.Second, func(st InteractionState) bool {
		return st.Clicks >= 1 && st.Text == "hi"
	})

	writePTYBytes(t, s.viewer, "\x1b[116;6u")
	waitForPTYContains(t, s.viewer, "New Tab")
	writePTYBytes(t, s.viewer, "\x1b[108;6u"+targets.greenURL+"\r")
	waitForPTYContains(t, s.viewer, "Local Green")
	waitForSHMFrameMatch(t, s.vt, shmFrameExpect{
		desc: "green second tab SHM frame",
		match: func(f CapturedKittyFrame) bool {
			return isGreenPixel(f.SamplePixel(image.Pt(f.Width/2, f.Height/2)))
		},
	})

	writePTYBytes(t, s.viewer, "\x1b[9;5u")
	if err := s.viewer.Resize(pty.Winsize{Cols: 60, Rows: 20, X: 600, Y: 400}); err != nil {
		t.Fatalf("viewer.Resize() error = %v", err)
	}
	targets.interaction.WaitFor(t, 8*time.Second, func(st InteractionState) bool {
		return st.InnerWidth == 600 && st.InnerHeight == 360
	})
	waitForSHMFrameMatch(t, s.vt, shmFrameExpect{
		desc: "600x360 resized SHM frame",
		match: func(f CapturedKittyFrame) bool {
			return f.Width == 600 && f.Height == 360
		},
	})
}

func verifyHostlessAttachReusesDaemon(t *testing.T, ctx context.Context, local *LocalIsolatedEnv, daemonPID int) {
	t.Helper()
	viewer2, err := local.StartLocalPTY(ctx, pty.Winsize{Cols: 80, Rows: 24, X: 800, Y: 480}, "attach")
	if err != nil {
		t.Fatalf("StartLocalPTY(attach) error = %v", err)
	}
	defer viewer2.Close()

	vt2 := NewVirtualKittyTerminal(viewer2, VirtualKittyConfig{SupportSHM: true, SupportFile: true})
	waitForAnySHMFrame(t, vt2)
	waitForRawMode(t, viewer2)

	writePTYBytes(t, viewer2, "\x1b[113;5u")
	waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
	defer waitCancel()
	if err := viewer2.Wait(waitCtx); err != nil {
		t.Fatalf("second local attach exit on Ctrl+Q error = %v", err)
	}
	if gotPID := local.Harness.DaemonPID(); gotPID != daemonPID {
		t.Fatalf("Host Daemon PID changed on hostless attach: got %d, want %d", gotPID, daemonPID)
	}
	local.AssertSSHNotInvoked(t)
}

func TestE2ELocalModeAgentBrowserIsolationAndTakeover(t *testing.T) {
	agentBin := requireAgentBrowser(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	site := NewTakeoverTestSite(t)
	cdpAddr := ReserveLocalAddr(t)
	local := NewLocalIsolatedEnv(t, testBinaryPath, cdpAddr)

	viewer, err := local.StartLocalPTY(ctx, pty.Winsize{Cols: 80, Rows: 24, X: 800, Y: 480})
	if err != nil {
		t.Fatalf("StartLocalPTY(zero args) error = %v", err)
	}
	defer viewer.Close()

	vt := NewVirtualKittyTerminal(viewer, VirtualKittyConfig{SupportSHM: true, SupportFile: true})
	waitForAnySHMFrame(t, vt)
	waitForRawMode(t, viewer)

	writePTYBytes(t, viewer, "\x1b[108;6u"+site.BaseURL+"/user\r")
	waitForPTYContains(t, viewer, "User Home")

	cdpURL := "http://" + cdpAddr
	if ids := FetchCDPPageIDs(t, cdpURL+"/json/list"); len(ids) != 0 {
		t.Fatalf("local CDP /json/list exposed User Space pages: %v", ids)
	}

	runAB := newAgentBrowserRunner(t, ctx, agentBrowserTarget{binary: agentBin, cdpURL: cdpURL})
	mustRunAB(t, runAB, "open", site.BaseURL+"/ab-app")
	if ids := FetchCDPPageIDs(t, cdpURL+"/json/list"); len(ids) != 1 {
		t.Fatalf("default Agent Space /json/list after open = %v, want 1 isolated agent tab", ids)
	}
	if ids := FetchCDPPageIDs(t, cdpURL+"/spaces/other/json/list"); len(ids) != 0 {
		t.Fatalf("/spaces/other/json/list exposed pages %v, want empty isolated space", ids)
	}

	waitForPTYContains(t, viewer, "agent ·")
	writePTYBytes(t, viewer, "\x1b[9;5u")
	waitForPTYContains(t, viewer, "● LIVE")
	writePTYBytes(t, viewer, "\x1b[112;6u")
	waitForPTYContains(t, viewer, "‖ PAUSED")

	verifyAgentBrowserPausedAndResumed(t, viewer, runAB)
	local.AssertSSHNotInvoked(t)
}

func waitForAnySHMFrame(t *testing.T, vt *VirtualKittyTerminal) {
	t.Helper()
	waitForSHMFrameMatch(t, vt, shmFrameExpect{
		desc: "initial SHM frame",
		match: func(f CapturedKittyFrame) bool {
			return f.Width > 0 && f.Height > 0
		},
	})
}

func waitForSHMFrameMatch(t *testing.T, vt *VirtualKittyTerminal, want shmFrameExpect) {
	t.Helper()
	waitForCondition(t, 15*time.Second, func() error {
		if err := vt.Step(); err != nil {
			return err
		}
		for i := len(vt.Frames) - 1; i >= 0; i-- {
			f := vt.Frames[i]
			if f.Medium == "s" && want.match(f) {
				return nil
			}
		}
		return fmt.Errorf("waiting for %s (captured=%d queries=%v)", want.desc, len(vt.Frames), vt.QueriesSeen)
	})
}
