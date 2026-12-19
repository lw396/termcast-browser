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

func TestE2EAgentSpaceMonitoringScalingClickAndTakeoverOverPTY(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
	defer cancel()

	site := NewTakeoverTestSite(t)
	cdpAddr := ReserveLocalAddr(t)
	h := NewHarness(t, testBinaryPath)
	startHarnessServe(t, ctx, h, "--cdp-addr", cdpAddr, "--initial-url", site.BaseURL+"/user", "--codec", "vp8")

	agentCDP, agentSess := openE2EAgentPage1200x600(t, cdpAddr, site)
	viewer, err := h.StartAttach(ctx, pty.Winsize{Cols: 80, Rows: 24, X: 800, Y: 480}, "--codec", "vp8")
	if err != nil {
		t.Fatalf("StartAttach() error = %v", err)
	}
	defer viewer.Close()

	waitForRawMode(t, viewer)
	waitForPTYContains(t, viewer, "User Home", "[agent]")
	writePTYBytes(t, viewer, "\x1b[9;5u")
	waitForPTYContains(t, viewer, "[agent:LIVE]")

	if err := viewer.Resize(pty.Winsize{Cols: 60, Rows: 20, X: 600, Y: 400}); err != nil {
		t.Fatalf("viewer.Resize() error = %v", err)
	}
	waitForLetterboxedKittyFrame(t, viewer, image.Pt(600, 360))
	if widthStr, ok := agentCDP.EvalString(agentSess, "window.innerWidth + 'x' + window.innerHeight"); !ok || widthStr != "1200x600" {
		t.Fatalf("Agent page viewport after PTY shrink = %q (ok=%v), want 1200x600", widthStr, ok)
	}

	writeSGRClick(t, viewer, image.Pt(47, 6))
	site.WaitForAgent(t, 8*time.Second, func(s AgentPageState) bool { return s.TargetClicks >= 1 })

	writePTYBytes(t, viewer, "\x1b[112;6u")
	waitForPTYContains(t, viewer, "[agent:PAUSED]")
	verifyAgentWritesBlockedWhilePaused(t, agentCDP, agentSess)
	verifyBadgeClickResumesAgent(t, viewer, agentSession{cdp: agentCDP, id: agentSess})
}

func writePTYBytes(t *testing.T, viewer *PTYProcess, seq string) {
	t.Helper()
	if _, err := viewer.Write([]byte(seq)); err != nil {
		t.Fatalf("viewer.Write(%q) error = %v", seq, err)
	}
}

func openE2EAgentPage1200x600(t *testing.T, cdpAddr string, site *TakeoverTestSite) (*CDPTestClient, string) {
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

type agentSession struct {
	cdp *CDPTestClient
	id  string
}

func verifyBadgeClickResumesAgent(t *testing.T, viewer *PTYProcess, agent agentSession) {
	t.Helper()
	writeSGRClick(t, viewer, image.Pt(52, 2))
	waitForCondition(t, 8*time.Second, func() error {
		resp := agent.cdp.CallSession(agent.id, "Runtime.evaluate", map[string]any{
			"expression":    "'resumed-ok'",
			"returnByValue": true,
		})
		if resp.Error != nil {
			return fmt.Errorf("still paused: %+v", resp.Error)
		}
		return nil
	})
}

func verifyAgentWritesBlockedWhilePaused(t *testing.T, agentCDP *CDPTestClient, agentSess string) {
	t.Helper()
	resp := agentCDP.CallSession(agentSess, "Runtime.evaluate", map[string]any{
		"expression":    "1+1",
		"returnByValue": true,
	})
	if resp.Error == nil {
		t.Fatal("Agent Runtime.evaluate succeeded while paused, want takeover JSON-RPC error")
	}
	lower := strings.ToLower(resp.Error.Message)
	if resp.Error.Code != -32000 || !strings.Contains(lower, "takeover") || !strings.Contains(lower, "paused") {
		t.Fatalf("unexpected takeover error = %+v", resp.Error)
	}

	inputResp := agentCDP.CallSession(agentSess, "Input.dispatchMouseEvent", map[string]any{
		"type": "mouseMoved", "x": 10, "y": 10,
	})
	if inputResp.Error == nil || !strings.Contains(strings.ToLower(inputResp.Error.Message), "takeover") {
		t.Fatalf("Agent Input.dispatchMouseEvent while paused = %+v, want takeover error", inputResp.Error)
	}
}

func TestE2EAgentSpaceTakeoverWithAgentBrowser(t *testing.T) {
	agentBin := requireAgentBrowser(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	site := NewTakeoverTestSite(t)
	cdpAddr := ReserveLocalAddr(t)
	h := NewHarness(t, testBinaryPath)
	startHarnessServe(t, ctx, h, "--cdp-addr", cdpAddr, "--initial-url", site.BaseURL+"/user", "--codec", "vp8")

	runAB := newAgentBrowserRunner(t, ctx, agentBrowserTarget{binary: agentBin, cdpURL: "http://" + cdpAddr})
	mustRunAB(t, runAB, "open", site.BaseURL+"/ab-app")

	viewer, err := h.StartAttach(ctx, pty.Winsize{Cols: 80, Rows: 24, X: 800, Y: 480}, "--codec", "vp8")
	if err != nil {
		t.Fatalf("StartAttach() error = %v", err)
	}
	defer viewer.Close()

	waitForRawMode(t, viewer)
	waitForPTYContains(t, viewer, "User Home", "[agent]")
	writePTYBytes(t, viewer, "\x1b[9;5u")
	waitForPTYContains(t, viewer, "[agent:LIVE]")
	writePTYBytes(t, viewer, "\x1b[112;6u")
	waitForPTYContains(t, viewer, "[agent:PAUSED]")

	verifyAgentBrowserPausedAndResumed(t, viewer, runAB)
}

func verifyAgentBrowserPausedAndResumed(t *testing.T, viewer *PTYProcess, runAB func(...string) (CommandResult, error)) {
	t.Helper()
	res, err := runAB("eval", "document.getElementById('count').textContent")
	combined := strings.ToLower(res.Stdout + "\n" + res.Stderr)
	if err == nil {
		t.Fatalf("agent-browser eval succeeded while paused, stdout=%q stderr=%q", res.Stdout, res.Stderr)
	}
	if !strings.Contains(combined, "takeover") && !strings.Contains(combined, "paused") {
		t.Fatalf("agent-browser paused error not readable: err=%v stdout=%q stderr=%q", err, res.Stdout, res.Stderr)
	}

	writePTYBytes(t, viewer, "\x1b[112;6u")
	waitForCondition(t, 10*time.Second, func() error {
		clickRes, clickErr := runAB("click", "#inc")
		if clickErr != nil {
			return fmt.Errorf("click failed: %v (%s %s)", clickErr, clickRes.Stdout, clickRes.Stderr)
		}
		return nil
	})
	evalRes := mustRunAB(t, runAB, "eval", "document.getElementById('count').textContent")
	if !strings.Contains(evalRes.Stdout, "1") {
		t.Fatalf("agent-browser eval after resume = %q, want count 1", evalRes.Stdout)
	}
}

func waitForLetterboxedKittyFrame(t *testing.T, viewer *PTYProcess, want image.Point) {
	t.Helper()
	waitForCondition(t, 12*time.Second, func() error {
		frames := extractDecodedKittyFrames(viewer.Output())
		if len(frames) == 0 {
			return fmt.Errorf("no Kitty frames decoded yet")
		}
		last := frames[len(frames)-1]
		if last.width != want.X || last.height != want.Y {
			return fmt.Errorf("latest frame size = %dx%d, want %dx%d", last.width, last.height, want.X, want.Y)
		}
		top := samplePixel(last, image.Pt(last.width/2, 10))
		mid := samplePixel(last, image.Pt(last.width/2, last.height/2))
		bot := samplePixel(last, image.Pt(last.width/2, last.height-10))
		topBlack := top.R < 20 && top.G < 20 && top.B < 20
		botBlack := bot.R < 20 && bot.G < 20 && bot.B < 20
		if topBlack && botBlack && isBluePixel(mid) {
			return nil
		}
		return fmt.Errorf("latest %dx%d frame top=%v mid=%v bot=%v not letterboxed blue", last.width, last.height, top, mid, bot)
	})
}
