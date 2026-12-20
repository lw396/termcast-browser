//go:build linux

package e2e

import (
	"context"
	"fmt"
	"image"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
)

func TestE2EHiDPIDPR2ZoomAndAgentIsolationOverPTY(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	site := NewHiDPIZoomSite(t)
	cdpAddr := ReserveLocalAddr(t)
	h := NewHarness(t, testBinaryPath)
	h.StartServeReady(t, ctx, "--cdp-addr", cdpAddr, "--initial-url", site.BaseURL+"/user", "--codec", "vp8")

	agentCDP, agentSess := openHiDPIAgentPage1200x600(t, cdpAddr, site)
	viewer, err := h.StartAttach(ctx, pty.Winsize{Cols: 80, Rows: 24, X: 800, Y: 480}, "--codec", "vp8", "--dpr", "2")
	if err != nil {
		t.Fatalf("StartAttach(--dpr 2) error = %v", err)
	}
	defer viewer.Close()

	waitForRawMode(t, viewer)
	site.WaitForUser(t, 10*time.Second, func(s HiDPIUserState) bool {
		return s.InnerWidth == 400 && s.InnerHeight == 220 && s.DPR == 2
	})
	waitForKittyPlacement(t, viewer, image.Pt(80, 22), image.Pt(400, 220), image.Pt(800, 440))

	verifyHiDPIClickAndWheel(t, viewer, site)
	verifyHiDPIZoomControls(t, viewer, site)
	verifyAgentSpaceUntouchedUnderHiDPIZoom(t, viewer, site, agentSession{cdp: agentCDP, id: agentSess})
}

func TestE2EHiDPIDPRAutoOnRetinaPTY(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()

	site := NewHiDPIZoomSite(t)
	h := NewHarness(t, testBinaryPath)
	h.StartServeReady(t, ctx, "--initial-url", site.BaseURL+"/user", "--codec", "vp8")

	// 80x24 with 1600x960 px => 20x40 px cells => auto DPR = 2.
	viewer, err := h.StartAttach(ctx, pty.Winsize{Cols: 80, Rows: 24, X: 1600, Y: 960}, "--codec", "vp8", "--dpr", "auto")
	if err != nil {
		t.Fatalf("StartAttach(--dpr auto) error = %v", err)
	}
	defer viewer.Close()

	waitForRawMode(t, viewer)
	site.WaitForUser(t, 10*time.Second, func(s HiDPIUserState) bool {
		return s.InnerWidth == 800 && s.InnerHeight == 440 && s.DPR == 2
	})
	waitForKittyPlacement(t, viewer, image.Pt(80, 22), image.Pt(800, 440), image.Pt(1600, 880))
}

func TestE2EHiDPIZoomDoesNotAffectAgentBrowser(t *testing.T) {
	agentBin := requireAgentBrowser(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	site := NewHiDPIZoomSite(t)
	cdpAddr := ReserveLocalAddr(t)
	h := NewHarness(t, testBinaryPath)
	h.StartServeReady(t, ctx, "--cdp-addr", cdpAddr, "--initial-url", site.BaseURL+"/user", "--codec", "vp8")

	viewer, err := h.StartAttach(ctx, pty.Winsize{Cols: 80, Rows: 24, X: 800, Y: 480}, "--codec", "vp8", "--dpr", "2")
	if err != nil {
		t.Fatalf("StartAttach(--dpr 2) error = %v", err)
	}
	defer viewer.Close()

	waitForRawMode(t, viewer)
	site.WaitForUser(t, 10*time.Second, func(s HiDPIUserState) bool {
		return s.InnerWidth == 400 && s.DPR == 2
	})
	writePTYBytes(t, viewer, "\x1b[61;5u")
	site.WaitForUser(t, 6*time.Second, func(s HiDPIUserState) bool {
		return s.InnerWidth < 400 && s.DPR > 2
	})

	runAB := newAgentBrowserRunner(t, ctx, agentBrowserTarget{binary: agentBin, cdpURL: "http://" + cdpAddr})
	mustRunAB(t, runAB, "open", site.BaseURL+"/agent")
	mustRunAB(t, runAB, "click", "#inc")

	evalOut := mustRunAB(t, runAB, "eval", "document.getElementById('count').textContent + '|' + window.devicePixelRatio + '|' + window.innerWidth")
	if !strings.Contains(evalOut.Stdout, "1|1|") {
		t.Fatalf("agent-browser eval under HiDPI+zoom = %q, want count=1 and dpr=1", evalOut.Stdout)
	}
}

func openHiDPIAgentPage1200x600(t *testing.T, cdpAddr string, site *HiDPIZoomSite) (*CDPTestClient, string) {
	t.Helper()
	agentCDP := DialCDPBrowser(t, "http://"+cdpAddr+"/json/version")
	_, agentSess := agentCDP.CreateAndAttach("about:blank")
	if resp := agentCDP.CallSession(agentSess, "Emulation.setDeviceMetricsOverride", map[string]any{
		"width": 1200, "height": 600, "deviceScaleFactor": 1, "mobile": false,
	}); resp.Error != nil {
		t.Fatalf("Agent Emulation.setDeviceMetricsOverride error = %+v", resp.Error)
	}
	if resp := agentCDP.CallSession(agentSess, "Page.navigate", map[string]any{"url": site.BaseURL + "/agent"}); resp.Error != nil {
		t.Fatalf("Agent Page.navigate error = %+v", resp.Error)
	}
	site.WaitForAgent(t, 10*time.Second, func(s AgentPageState) bool { return s.InnerWidth == 1200 && s.InnerHeight == 600 })
	return agentCDP, agentSess
}

func verifyHiDPIClickAndWheel(t *testing.T, viewer *PTYProcess, site *HiDPIZoomSite) {
	t.Helper()
	// Target button is at CSS (200..260, 100..140). At dpr=2 on 800x480 (10x20 cells, topBar=2):
	// col=47 -> physX=465 -> cssX=232.5; row=15 -> canvasRow=13 -> physY=250 -> cssY=125.
	writeSGRClick(t, viewer, image.Pt(47, 15))
	writePTYBytes(t, viewer, "\x1b[<65;47;15M")

	site.WaitForUser(t, 6*time.Second, func(s HiDPIUserState) bool {
		return s.TargetClicks >= 1 && s.WheelCount >= 1
	})
	snap := site.UserSnapshot()
	if math.Abs(snap.LastClickX-232.5) > 2 || math.Abs(snap.LastClickY-125) > 2 {
		t.Fatalf("HiDPI click coords = (%.1f, %.1f), want near (232.5, 125)", snap.LastClickX, snap.LastClickY)
	}
	if math.Abs(snap.LastWheelX-232.5) > 2 || math.Abs(snap.LastWheelY-125) > 2 || snap.LastDeltaY <= 0 {
		t.Fatalf("HiDPI wheel = (%.1f, %.1f) dy=%.1f, want near (232.5, 125) dy>0", snap.LastWheelX, snap.LastWheelY, snap.LastDeltaY)
	}
}

func verifyHiDPIZoomControls(t *testing.T, viewer *PTYProcess, site *HiDPIZoomSite) {
	t.Helper()
	beforeClicks := site.UserSnapshot().TargetClicks

	// Ctrl+= twice: 1.0 -> 1.1 -> 1.25 (CSS 320x176, effective DPR 2.5).
	writePTYBytes(t, viewer, "\x1b[61;5u\x1b[61;5u")
	site.WaitForUser(t, 6*time.Second, func(s HiDPIUserState) bool {
		return s.InnerWidth == 320 && s.InnerHeight == 176 && math.Abs(s.DPR-2.5) < 0.01
	})
	waitForPTYContains(t, viewer, "Zoom 125%")

	// At 125% zoom (eff DPR=2.5), CSS (230, 124) is at phys (575, 310) -> col=58, row=18.
	writeSGRClick(t, viewer, image.Pt(58, 18))
	site.WaitForUser(t, 6*time.Second, func(s HiDPIUserState) bool {
		return s.TargetClicks > beforeClicks
	})

	// Ctrl+- zooms back down (1.25 -> 1.1).
	writePTYBytes(t, viewer, "\x1b[45;5u")
	site.WaitForUser(t, 6*time.Second, func(s HiDPIUserState) bool {
		return s.InnerWidth > 320 && s.InnerWidth < 400 && s.DPR < 2.5 && s.DPR > 2.0
	})

	// Ctrl+0 resets zoom to 100% (400x220, DPR=2).
	writePTYBytes(t, viewer, "\x1b[48;5u")
	site.WaitForUser(t, 6*time.Second, func(s HiDPIUserState) bool {
		return s.InnerWidth == 400 && s.InnerHeight == 220 && s.DPR == 2
	})
	waitForPTYContains(t, viewer, "Zoom 100%")
}

func verifyAgentSpaceUntouchedUnderHiDPIZoom(t *testing.T, viewer *PTYProcess, site *HiDPIZoomSite, agent agentSession) {
	t.Helper()
	// Zoom User Space in before switching to Agent Space.
	writePTYBytes(t, viewer, "\x1b[61;5u")
	site.WaitForUser(t, 6*time.Second, func(s HiDPIUserState) bool { return s.InnerWidth < 400 })

	waitForPTYContains(t, viewer, "agent ·")
	writePTYBytes(t, viewer, "\x1b[9;5u")
	waitForPTYContains(t, viewer, "● LIVE")

	// Attempt Ctrl+= on Agent Space; must be ignored and keep Agent viewport untouched.
	writePTYBytes(t, viewer, "\x1b[61;5u")
	time.Sleep(250 * time.Millisecond)

	metrics, ok := agent.cdp.EvalString(agent.id, "window.innerWidth + 'x' + window.innerHeight + '@' + window.devicePixelRatio")
	if !ok || metrics != "1200x600@1" {
		t.Fatalf("Agent Space metrics under HiDPI+zoom = %q (ok=%v), want 1200x600@1", metrics, ok)
	}

	// Agent 1200x600 letterboxed in 800x440 physical canvas => content 800x400 at Y offset 20.
	// Agent button at (860..1020, 40..160) => canvas (573..680, 46..126) => col=62, canvasRow=5 => row=7.
	writeSGRClick(t, viewer, image.Pt(62, 7))
	site.WaitForAgent(t, 8*time.Second, func(s AgentPageState) bool { return s.TargetClicks >= 1 })
}

func waitForKittyPlacement(t *testing.T, viewer *PTYProcess, wantCells image.Point, wantDims ...image.Point) {
	t.Helper()
	waitForCondition(t, 10*time.Second, func() error {
		frames := ExtractInlineKittyFrames(viewer.Output())
		for _, f := range frames {
			if f.Cols != wantCells.X || f.Rows != wantCells.Y {
				continue
			}
			for _, d := range wantDims {
				if f.Width == d.X && f.Height == d.Y {
					return nil
				}
			}
		}
		return fmt.Errorf("no Kitty frame matching cells=%v dims in %v (%d frames decoded)", wantCells, wantDims, len(frames))
	})
}
