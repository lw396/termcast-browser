//go:build linux

package e2e

import (
	"context"
	"fmt"
	"image"
	"os"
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

	serveCmd, err := h.StartServe("--cdp-addr", cdpAddr, "--initial-url", site.BaseURL+"/user", "--codec", "vp8")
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

	// External CDP Agent creates a 1200x600 page in default Agent Space.
	agentCDP := DialCDPBrowser(t, "http://"+cdpAddr+"/json/version")
	_, agentSess := agentCDP.CreateAndAttach("about:blank")
	if resp := agentCDP.CallSession(agentSess, "Emulation.setDeviceMetricsOverride", map[string]any{
		"width": 1200, "height": 600, "deviceScaleFactor": 1, "mobile": false,
	}); resp.Error != nil {
		t.Fatalf("Agent Emulation.setDeviceMetricsOverride error = %+v", resp.Error)
	}
	if resp := agentCDP.CallSession(agentSess, "Page.navigate", map[string]any{
		"url": site.BaseURL + "/agent",
	}); resp.Error != nil {
		t.Fatalf("Agent Page.navigate error = %+v", resp.Error)
	}
	site.WaitForAgent(t, 10*time.Second, func(s AgentPageState) bool {
		return s.InnerWidth == 1200 && s.InnerHeight == 600
	})

	viewer, err := h.StartAttach(ctx, pty.Winsize{Cols: 80, Rows: 24, X: 800, Y: 480}, "--codec", "vp8")
	if err != nil {
		t.Fatalf("StartAttach() error = %v", err)
	}
	defer viewer.Close()

	waitForRawMode(t, viewer)
	waitForPTYContains(t, viewer, "User Home", "[agent]")

	// Switch Focused Page to Agent Space via Ctrl+Tab.
	if _, err := viewer.Write([]byte("\x1b[9;5u")); err != nil {
		t.Fatalf("Write(Ctrl+Tab) error = %v", err)
	}
	waitForPTYContains(t, viewer, "[agent:LIVE]")

	// Shrink PTY to 60x20 (600x400 px -> canvas 600x360 px -> 30px top/bottom letterbox for 1200x600).
	if err := viewer.Resize(pty.Winsize{Cols: 60, Rows: 20, X: 600, Y: 400}); err != nil {
		t.Fatalf("viewer.Resize() error = %v", err)
	}
	waitForLetterboxedKittyFrame(t, viewer, 600, 360)

	// Verify Agent page viewport stayed strictly 1200x600 despite PTY shrink.
	widthStr, ok := agentCDP.EvalString(agentSess, "window.innerWidth + 'x' + window.innerHeight")
	if !ok || widthStr != "1200x600" {
		t.Fatalf("Agent page viewport after PTY shrink = %q (ok=%v), want 1200x600", widthStr, ok)
	}

	// Click cell (47, 6) -> canvas (465, 70) -> inverse letterbox (930, 80) -> hits #target at [900..960]x[40..100].
	writeSGRClick(t, viewer, image.Pt(47, 6))
	site.WaitForAgent(t, 8*time.Second, func(s AgentPageState) bool {
		return s.TargetClicks >= 1
	})

	// Press Ctrl+Shift+P -> pauses Agent Space and blocks Agent CDP writes with a clear takeover error.
	if _, err := viewer.Write([]byte("\x1b[112;6u")); err != nil {
		t.Fatalf("Write(Ctrl+Shift+P) error = %v", err)
	}
	waitForPTYContains(t, viewer, "[agent:PAUSED]")

	verifyAgentWritesBlockedWhilePaused(t, agentCDP, agentSess)

	// Click Row 2 [agent:PAUSED] badge (col 52, row 2 on 60-col PTY) -> resumes Agent Space.
	writeSGRClick(t, viewer, image.Pt(52, 2))
	waitForCondition(t, 8*time.Second, func() error {
		resp := agentCDP.CallSession(agentSess, "Runtime.evaluate", map[string]any{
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
	if os.Getenv("TERMCAST_E2E_AGENT_BROWSER") != "1" {
		t.Skip("set TERMCAST_E2E_AGENT_BROWSER=1 to run Tier 2 agent-browser takeover E2E")
	}
	agentBin := FindAgentBrowserBinary()
	if agentBin == "" {
		t.Skip("agent-browser binary not found in PATH or AGENT_BROWSER_BIN")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	site := NewTakeoverTestSite(t)
	cdpAddr := ReserveLocalAddr(t)
	cdpURL := "http://" + cdpAddr
	h := NewHarness(t, testBinaryPath)

	serveCmd, err := h.StartServe("--cdp-addr", cdpAddr, "--initial-url", site.BaseURL+"/user", "--codec", "vp8")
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

	sessionName := fmt.Sprintf("tb-takeover-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = RunAgentBrowser(cleanCtx, AgentBrowserRun{
			Binary: agentBin, CDPAddr: cdpURL, Session: sessionName, Args: []string{"close"},
		})
	})

	runAB := func(args ...string) (CommandResult, error) {
		return RunAgentBrowser(ctx, AgentBrowserRun{
			Binary: agentBin, CDPAddr: cdpURL, Session: sessionName, Args: args,
		})
	}

	if res, err := runAB("open", site.BaseURL+"/ab-app"); err != nil {
		t.Fatalf("agent-browser open failed: %v\nstdout=%s\nstderr=%s", err, res.Stdout, res.Stderr)
	}

	viewer, err := h.StartAttach(ctx, pty.Winsize{Cols: 80, Rows: 24, X: 800, Y: 480}, "--codec", "vp8")
	if err != nil {
		t.Fatalf("StartAttach() error = %v", err)
	}
	defer viewer.Close()

	waitForRawMode(t, viewer)
	waitForPTYContains(t, viewer, "User Home", "[agent]")

	// Switch Focused Page to Agent Space and press Ctrl+Shift+P to pause.
	if _, err := viewer.Write([]byte("\x1b[9;5u")); err != nil {
		t.Fatalf("Write(Ctrl+Tab) error = %v", err)
	}
	waitForPTYContains(t, viewer, "[agent:LIVE]")

	if _, err := viewer.Write([]byte("\x1b[112;6u")); err != nil {
		t.Fatalf("Write(Ctrl+Shift+P pause) error = %v", err)
	}
	waitForPTYContains(t, viewer, "[agent:PAUSED]")

	// While paused, real agent-browser write command must fail with a readable human-takeover error.
	res, err := runAB("eval", "document.getElementById('count').textContent")
	combined := strings.ToLower(res.Stdout + "\n" + res.Stderr)
	if err == nil {
		t.Fatalf("agent-browser eval succeeded while paused, stdout=%q stderr=%q", res.Stdout, res.Stderr)
	}
	if !strings.Contains(combined, "takeover") && !strings.Contains(combined, "paused") {
		t.Fatalf("agent-browser paused error not readable: err=%v stdout=%q stderr=%q", err, res.Stdout, res.Stderr)
	}

	// Press Ctrl+Shift+P again to resume Agent control.
	if _, err := viewer.Write([]byte("\x1b[112;6u")); err != nil {
		t.Fatalf("Write(Ctrl+Shift+P resume) error = %v", err)
	}
	waitForCondition(t, 10*time.Second, func() error {
		clickRes, clickErr := runAB("click", "#inc")
		if clickErr != nil {
			return fmt.Errorf("click failed: %v (%s %s)", clickErr, clickRes.Stdout, clickRes.Stderr)
		}
		return nil
	})

	evalRes, err := runAB("eval", "document.getElementById('count').textContent")
	if err != nil || !strings.Contains(evalRes.Stdout, "1") {
		t.Fatalf("agent-browser eval after resume = %q (err=%v, stderr=%q), want count 1", evalRes.Stdout, err, evalRes.Stderr)
	}
}

func waitForLetterboxedKittyFrame(t *testing.T, viewer *PTYProcess, wantW, wantH int) {
	t.Helper()
	waitForCondition(t, 12*time.Second, func() error {
		frames := extractDecodedKittyFrames(viewer.Output())
		if len(frames) == 0 {
			return fmt.Errorf("no Kitty frames decoded yet")
		}
		last := frames[len(frames)-1]
		if last.width != wantW || last.height != wantH {
			return fmt.Errorf("latest frame size = %dx%d, want %dx%d", last.width, last.height, wantW, wantH)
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
