//go:build unix

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestE2ECDPProxySharedCookieAndWorkspaceIsolation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	pageSrv, cookieSetCh := startCookieE2EServer(t, "tb_e2e_cookie", "human-login-ok")
	cdpAddr := startIsolatedServeForE2E(t, ctx, pageSrv.URL+"/user-login", cookieSetCh)

	base := "http://" + cdpAddr
	defaultClient := DialCDPBrowser(t, base+"/json/version")
	spaceBClient := DialCDPBrowser(t, base+"/spaces/b/json/version")

	if ids := defaultClient.PageTargetIDs(); len(ids) != 0 {
		t.Fatalf("default Agent Space saw User Space tabs: %v", ids)
	}
	if ids := spaceBClient.PageTargetIDs(); len(ids) != 0 {
		t.Fatalf("/spaces/b saw User Space tabs: %v", ids)
	}
	if ids := FetchCDPPageIDs(t, base+"/json/list"); len(ids) != 0 {
		t.Fatalf("GET /json/list exposed User Space tabs: %v", ids)
	}

	defaultID, defaultSess := defaultClient.CreateAndAttach(pageSrv.URL + "/agent-check")
	spaceBID, spaceBSess := spaceBClient.CreateAndAttach(pageSrv.URL + "/agent-check")

	waitForCDPEvalContains(defaultClient, defaultSess, "tb_e2e_cookie=human-login-ok")
	waitForCDPEvalContains(spaceBClient, spaceBSess, "tb_e2e_cookie=human-login-ok")

	assertOnlyPageVisible(defaultClient, base+"/json/list", defaultID)
	assertOnlyPageVisible(spaceBClient, base+"/spaces/b/json/list", spaceBID)

	if resp := defaultClient.CallSession(defaultSess, "Page.bringToFront", nil); resp.Error != nil {
		t.Fatalf("Page.bringToFront error = %+v", resp.Error)
	}
	if resp := spaceBClient.Call("Target.activateTarget", map[string]any{"targetId": spaceBID}); resp.Error != nil {
		t.Fatalf("Target.activateTarget error = %+v", resp.Error)
	}
}

func TestE2ECDPProxyAgentBrowserSmoke(t *testing.T) {
	agentBin := requireAgentBrowser(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	pageSrv, cookieSetCh := startCookieE2EServer(t, "tb_ab_cookie", "shared-with-ab")
	cdpURL := "http://" + startIsolatedServeForE2E(t, ctx, pageSrv.URL+"/user-login", cookieSetCh)
	runAB := newAgentBrowserRunner(t, ctx, agentBrowserTarget{binary: agentBin, cdpURL: cdpURL})

	mustRunAB(t, runAB, "open", pageSrv.URL+"/app")
	if snap := mustRunAB(t, runAB, "snapshot"); !strings.Contains(snap.Stdout, "Click Me") {
		t.Fatalf("agent-browser snapshot missing button:\n%s", snap.Stdout)
	}
	mustRunAB(t, runAB, "click", "#inc")

	evalOut := mustRunAB(t, runAB, "eval", "document.getElementById('count').textContent + '|' + document.cookie")
	if !strings.Contains(evalOut.Stdout, "1|") || !strings.Contains(evalOut.Stdout, "tb_ab_cookie=shared-with-ab") {
		t.Fatalf("agent-browser eval = %q, want click count 1 and shared cookie", evalOut.Stdout)
	}
	if ids := FetchCDPPageIDs(t, cdpURL+"/json/list"); len(ids) != 1 {
		t.Fatalf("default Agent Space page count = %d (%v), want 1 isolated agent tab", len(ids), ids)
	}
	if ids := FetchCDPPageIDs(t, cdpURL+"/spaces/other/json/list"); len(ids) != 0 {
		t.Fatalf("/spaces/other saw pages %v, want isolated empty list", ids)
	}
}

type agentBrowserTarget struct {
	binary string
	cdpURL string
}

func requireAgentBrowser(t *testing.T) string {
	t.Helper()
	if os.Getenv("TERMCAST_E2E_AGENT_BROWSER") != "1" {
		t.Skip("set TERMCAST_E2E_AGENT_BROWSER=1 to run Tier 2 agent-browser E2E test")
	}
	agentBin := FindAgentBrowserBinary()
	if agentBin == "" {
		t.Skip("agent-browser binary not found in PATH or AGENT_BROWSER_BIN")
	}
	return agentBin
}

func newAgentBrowserRunner(t *testing.T, ctx context.Context, target agentBrowserTarget) func(...string) (CommandResult, error) {
	t.Helper()
	sessionName := fmt.Sprintf("tb-e2e-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = RunAgentBrowser(cleanCtx, AgentBrowserRun{
			Binary: target.binary, CDPAddr: target.cdpURL, Session: sessionName, Args: []string{"close"},
		})
	})
	return func(args ...string) (CommandResult, error) {
		return RunAgentBrowser(ctx, AgentBrowserRun{
			Binary: target.binary, CDPAddr: target.cdpURL, Session: sessionName, Args: args,
		})
	}
}

func mustRunAB(t *testing.T, run func(...string) (CommandResult, error), args ...string) CommandResult {
	t.Helper()
	res, err := run(args...)
	if err != nil {
		t.Fatalf("agent-browser %v failed: %v\nstdout: %s\nstderr: %s", args, err, res.Stdout, res.Stderr)
	}
	return res
}

func startCookieE2EServer(t *testing.T, cookieName, cookieVal string) (*httptest.Server, <-chan struct{}) {
	t.Helper()
	cookieSetCh := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/user-login":
			http.SetCookie(w, &http.Cookie{Name: cookieName, Value: cookieVal, Path: "/"})
			once.Do(func() { close(cookieSetCh) })
			_, _ = w.Write([]byte(`<!doctype html><html><title>User Login</title><body>User Space Logged In</body></html>`))
		case "/app":
			_, _ = w.Write([]byte(`<!doctype html><html><head><title>Agent Interactive</title></head><body>` +
				`<button id="inc" onclick="window.__clicks=(window.__clicks||0)+1;document.getElementById('count').textContent=String(window.__clicks);">Click Me</button>` +
				`<span id="count">0</span></body></html>`))
		default:
			_, _ = fmt.Fprintf(w, `<!doctype html><html><title>Agent View</title><body>%s</body></html>`, r.Header.Get("Cookie"))
		}
	}))
	t.Cleanup(srv.Close)
	return srv, cookieSetCh
}

func startIsolatedServeForE2E(t *testing.T, ctx context.Context, initialURL string, readyCh <-chan struct{}) string {
	t.Helper()
	cdpAddr := ReserveLocalAddr(t)
	h := NewHarness(t, testBinaryPath)
	serveCmd, err := h.StartServe("--cdp-addr", cdpAddr, "--initial-url", initialURL)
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
	select {
	case <-readyCh:
	case <-ctx.Done():
		t.Fatal("timed out waiting for User Space initial page to set cookie")
	}
	return cdpAddr
}

func waitForCDPEvalContains(client *CDPTestClient, sessionID, wantSubstr string) {
	client.t.Helper()
	waitForCondition(client.t, 8*time.Second, func() error {
		val, ok := client.EvalString(sessionID, "document.cookie + '|' + document.body.innerText")
		if !ok {
			return fmt.Errorf("eval not ready yet")
		}
		if !strings.Contains(val, wantSubstr) {
			return fmt.Errorf("eval %q does not contain %q", val, wantSubstr)
		}
		return nil
	})
}

func assertOnlyPageVisible(client *CDPTestClient, listURL, wantID string) {
	client.t.Helper()
	httpIDs := FetchCDPPageIDs(client.t, listURL)
	if len(httpIDs) != 1 || httpIDs[0] != wantID {
		client.t.Fatalf("%s returned %v, want [%s]", listURL, httpIDs, wantID)
	}
	wsIDs := client.PageTargetIDs()
	if len(wsIDs) != 1 || wsIDs[0] != wantID {
		client.t.Fatalf("Target.getTargets returned %v, want [%s]", wsIDs, wantID)
	}
}
