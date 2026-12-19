package chrome_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"github.com/lw396/termcast-browser/internal/chrome"
)

func TestProxyWSTargetIsolationAndAutoAttach(t *testing.T) {
	upstream := newFakeUpstreamCDP(t)
	upstream.addTarget(fakeTarget{ID: "user-tab-1", Title: "Private Mail", URL: "https://mail.example"})

	proxy := startTestProxy(t, upstream.addr())
	proxy.RegisterUserPage("user-tab-1")

	connA := dialRawCDP(t, fmt.Sprintf("ws://%s/spaces/a/devtools/browser/fake-browser-id", proxy.Addr()))
	connB := dialRawCDP(t, fmt.Sprintf("ws://%s/spaces/b/devtools/browser/fake-browser-id", proxy.Addr()))

	enableDiscoveryAndAutoAttach(t, connA)
	assertNoTargetInEvents(t, connA.events, "user-tab-1")
	if ids := targetIDsFromGetTargets(t, connA.call("Target.getTargets", nil)); len(ids) != 0 {
		t.Fatalf("Space A initial getTargets = %v, want empty", ids)
	}
	assertHiddenTargetsResumedAndDetached(t, upstream)

	idA := mustCreateTargetID(t, connA, "https://a.example")
	idB := mustCreateTargetID(t, connB, "https://b.example")

	assertSingleGetTarget(t, connA, idA)
	assertSingleGetTarget(t, connB, idB)
	assertNoTargetInEvents(t, connA.events, idB)
	assertAttachRejected(t, connA, idB)
	assertAttachRejected(t, connA, "user-tab-1")
}

func TestProxyWSCreateTargetNewWindowFallbackAndOpenerInheritance(t *testing.T) {
	upstream := newFakeUpstreamCDP(t)
	upstream.rejectNewWindow = true

	proxy := startTestProxy(t, upstream.addr())
	connA := dialRawCDP(t, fmt.Sprintf("ws://%s/spaces/a/devtools/browser/fake-browser-id", proxy.Addr()))
	connB := dialRawCDP(t, fmt.Sprintf("ws://%s/spaces/b/devtools/browser/fake-browser-id", proxy.Addr()))

	if resp := connA.call("Target.setDiscoverTargets", map[string]any{"discover": true}); resp.Error != nil {
		t.Fatalf("setDiscoverTargets error: %+v", resp.Error)
	}
	createdID := mustCreateTargetID(t, connA, "https://a.example")

	upstream.mu.Lock()
	flags := append([]bool(nil), upstream.createTargetFlags...)
	upstream.mu.Unlock()
	if len(flags) != 2 || !flags[0] || flags[1] {
		t.Fatalf("upstream createTarget newWindow attempts = %v, want [true false]", flags)
	}

	popup := upstream.createTarget("https://a.example/popup", createdID)
	upstream.broadcastTargetCreated(t.Context(), popup)

	if idsA := targetIDsFromGetTargets(t, connA.call("Target.getTargets", nil)); len(idsA) != 2 {
		t.Fatalf("Space A getTargets after popup = %v, want parent + popup", idsA)
	}
	if idsB := targetIDsFromGetTargets(t, connB.call("Target.getTargets", nil)); len(idsB) != 0 {
		t.Fatalf("Space B getTargets after Space A popup = %v, want empty", idsB)
	}
}

func TestProxyBlocksFocusPreemptionAndUnauthorizedPageWS(t *testing.T) {
	upstream := newFakeUpstreamCDP(t)
	upstream.addTarget(fakeTarget{ID: "user-tab-1", Title: "User Tab", URL: "https://user.example"})

	proxy := startTestProxy(t, upstream.addr())
	proxy.RegisterUserPage("user-tab-1")
	proxy.SetFocusedPage("user-tab-1")

	connA := dialRawCDP(t, fmt.Sprintf("ws://%s/spaces/a/devtools/browser/fake-browser-id", proxy.Addr()))
	idA := mustCreateTargetID(t, connA, "https://a.example")

	assertFocusMethodsIntercepted(t, connA, idA)
	assertHTTPActivateIntercepted(t, "http://"+proxy.Addr(), idA)
	assertUpstreamNoFocusLeak(t, upstream, proxy)
	assertPageWSACL(t, proxy.Addr(), idA)
}

func TestProxyTakeoverPauseBlocksWritesAndResumesCleanly(t *testing.T) {
	upstream := newFakeUpstreamCDP(t)
	proxy := startTestProxy(t, upstream.addr())
	proxy.RegisterUserPage("user-tab-1")

	if err := proxy.SetAgentPaused("user", true); err == nil {
		t.Fatal("SetAgentPaused(user, true) succeeded, want error")
	}

	connA := dialRawCDP(t, fmt.Sprintf("ws://%s/spaces/a/devtools/browser/fake-browser-id", proxy.Addr()))
	connB := dialRawCDP(t, fmt.Sprintf("ws://%s/spaces/b/devtools/browser/fake-browser-id", proxy.Addr()))
	mustCreateTargetID(t, connA, "https://a.example")

	if err := proxy.SetAgentPaused("a", true); err != nil {
		t.Fatalf("SetAgentPaused(a, true) error = %v", err)
	}
	assertSpaceMarkedPaused(t, proxy, "a")
	assertPausedSpaceBlocksWrites(t, connA, "a")
	if resp := connB.call("Input.dispatchMouseEvent", map[string]any{"type": "mousePressed"}); resp.Error != nil {
		t.Fatalf("unpaused Space B Input.dispatchMouseEvent error = %+v", resp.Error)
	}
	assertPausedIsolationAndResume(t, proxy, connA)
}

func TestProxyTargetDestroyedDoesNotLeakAcrossSpaces(t *testing.T) {
	upstream := newFakeUpstreamCDP(t)
	upstream.addTarget(fakeTarget{ID: "user-tab-1", Title: "User", URL: "https://user.example"})

	proxy := startTestProxy(t, upstream.addr())
	proxy.RegisterUserPage("user-tab-1")

	connA := dialRawCDP(t, fmt.Sprintf("ws://%s/spaces/a/devtools/browser/fake-browser-id", proxy.Addr()))
	connB := dialRawCDP(t, fmt.Sprintf("ws://%s/spaces/b/devtools/browser/fake-browser-id", proxy.Addr()))
	connA.call("Target.setDiscoverTargets", map[string]any{"discover": true})
	connB.call("Target.setDiscoverTargets", map[string]any{"discover": true})

	pageA := mustCreateTargetID(t, connA, "https://a.example")
	connA.call("Target.closeTarget", map[string]any{"targetId": pageA})
	upstream.emitTargetDestroyed(t.Context(), pageA)
	upstream.emitTargetDestroyed(t.Context(), "user-tab-1")

	connA.call("Target.getTargets", nil)
	connB.call("Target.getTargets", nil)

	if !hasDestroyedEvent(connA.events, pageA) {
		t.Fatalf("Space A did not receive Target.targetDestroyed for own page %q", pageA)
	}
	if hasDestroyedEvent(connB.events, pageA) {
		t.Fatalf("Space B leaked Target.targetDestroyed for Space A page %q", pageA)
	}
	if hasDestroyedEvent(connA.events, "user-tab-1") || hasDestroyedEvent(connB.events, "user-tab-1") {
		t.Fatal("User Space Target.targetDestroyed leaked into Agent Space")
	}
}

func enableDiscoveryAndAutoAttach(t *testing.T, conn *rawCDPConn) {
	t.Helper()
	if resp := conn.call("Target.setDiscoverTargets", map[string]any{"discover": true}); resp.Error != nil {
		t.Fatalf("setDiscoverTargets error: %+v", resp.Error)
	}
	if resp := conn.call("Target.setAutoAttach", map[string]any{
		"autoAttach":             true,
		"waitForDebuggerOnStart": true,
		"flatten":                true,
	}); resp.Error != nil {
		t.Fatalf("setAutoAttach error: %+v", resp.Error)
	}
}

func assertNoTargetInEvents(t *testing.T, events []rawCDPMessage, targetID string) {
	t.Helper()
	for _, ev := range events {
		if strings.Contains(string(ev.Params), targetID) {
			t.Fatalf("target %q leaked in event %s: %s", targetID, ev.Method, string(ev.Params))
		}
	}
}

func assertHiddenTargetsResumedAndDetached(t *testing.T, upstream *fakeUpstreamCDP) {
	t.Helper()
	upstream.mu.Lock()
	resumed := len(upstream.resumedSessions)
	detached := len(upstream.detachedSessions)
	upstream.mu.Unlock()
	if resumed == 0 || detached == 0 {
		t.Fatalf("expected hidden auto-attached target to be resumed (%d) and detached (%d)", resumed, detached)
	}
}

func assertSingleGetTarget(t *testing.T, conn *rawCDPConn, wantID string) {
	t.Helper()
	ids := targetIDsFromGetTargets(t, conn.call("Target.getTargets", nil))
	if len(ids) != 1 || ids[0] != wantID {
		t.Fatalf("getTargets = %v, want [%s]", ids, wantID)
	}
}

func assertAttachRejected(t *testing.T, conn *rawCDPConn, targetID string) {
	t.Helper()
	if resp := conn.call("Target.attachToTarget", map[string]any{"targetId": targetID}); resp.Error == nil {
		t.Fatalf("attaching to hidden target %q succeeded, want CDP error", targetID)
	}
}

func assertFocusMethodsIntercepted(t *testing.T, conn *rawCDPConn, ownTargetID string) {
	t.Helper()
	if resp := conn.callSession("sess-1", "Page.bringToFront", nil); resp.Error != nil {
		t.Fatalf("Page.bringToFront error = %+v, want empty success", resp.Error)
	}
	if resp := conn.call("Target.activateTarget", map[string]any{"targetId": ownTargetID}); resp.Error != nil {
		t.Fatalf("Target.activateTarget(own) error = %+v, want empty success", resp.Error)
	}
	if resp := conn.call("Target.activateTarget", map[string]any{"targetId": "user-tab-1"}); resp.Error == nil {
		t.Fatal("Target.activateTarget(user-tab-1) succeeded, want CDP error")
	}
}

func assertHTTPActivateIntercepted(t *testing.T, base, ownTargetID string) {
	t.Helper()
	if code := httpGetJSON(t, base+"/spaces/a/json/activate/"+ownTargetID, nil); code != http.StatusOK {
		t.Fatalf("GET /spaces/a/json/activate/own status = %d, want 200", code)
	}
	if code := httpGetJSON(t, base+"/spaces/a/json/activate/user-tab-1", nil); code != http.StatusNotFound {
		t.Fatalf("GET /spaces/a/json/activate/user-tab-1 status = %d, want 404", code)
	}
}

func assertUpstreamNoFocusLeak(t *testing.T, upstream *fakeUpstreamCDP, proxy *chrome.Proxy) {
	t.Helper()
	upstream.mu.Lock()
	activated := append([]string(nil), upstream.activatedIDs...)
	brought := append([]string(nil), upstream.broughtToFront...)
	upstream.mu.Unlock()
	if len(activated) != 0 || len(brought) != 0 {
		t.Fatalf("focus methods leaked upstream: activated=%v broughtToFront=%v", activated, brought)
	}
	if got := proxy.WorkspaceState().FocusedPageID; got != "user-tab-1" {
		t.Fatalf("FocusedPageID = %q, want user-tab-1", got)
	}
}

func assertPageWSACL(t *testing.T, proxyAddr, ownTargetID string) {
	t.Helper()
	pageA := dialRawCDP(t, fmt.Sprintf("ws://%s/spaces/a/devtools/page/%s", proxyAddr, ownTargetID))
	if resp := pageA.call("Page.bringToFront", nil); resp.Error != nil {
		t.Fatalf("page WS Page.bringToFront error = %+v", resp.Error)
	}
	assertWSRejected404(t, fmt.Sprintf("ws://%s/spaces/a/devtools/page/user-tab-1", proxyAddr))
	assertWSRejected404(t, fmt.Sprintf("ws://%s/spaces/b/devtools/page/%s", proxyAddr, ownTargetID))
}

func assertWSRejected404(t *testing.T, wsURL string) {
	t.Helper()
	_, resp, err := websocket.Dial(t.Context(), wsURL, nil)
	if err == nil {
		t.Fatalf("dialing %s succeeded, want rejection", wsURL)
	}
	if resp != nil && resp.StatusCode != http.StatusNotFound {
		t.Fatalf("dial %s status = %d, want 404", wsURL, resp.StatusCode)
	}
}

func assertSpaceMarkedPaused(t *testing.T, proxy *chrome.Proxy, space string) {
	t.Helper()
	state := proxy.WorkspaceState()
	for _, pg := range state.Pages {
		if pg.Space == space && pg.AgentPaused {
			return
		}
	}
	t.Fatalf("WorkspaceState() did not mark space %q as paused: %+v", space, state)
}

func assertPausedSpaceBlocksWrites(t *testing.T, conn *rawCDPConn, space string) {
	t.Helper()
	writeMethods := []string{
		"Input.dispatchMouseEvent", "Input.dispatchKeyEvent",
		"Page.navigate", "Page.reload", "Page.navigateToHistoryEntry",
		"Runtime.evaluate", "Runtime.callFunctionOn",
		"DOM.setAttributeValue", "DOM.setOuterHTML", "DOM.removeNode",
		"Target.createTarget",
	}
	for _, method := range writeMethods {
		resp := conn.call(method, map[string]any{"url": "https://blocked.example"})
		if resp.Error == nil || resp.Error.Code != -32000 {
			t.Fatalf("paused %s %s = %+v, want -32000 error", space, method, resp.Error)
		}
		if !strings.Contains(resp.Error.Message, "Human takeover") || !strings.Contains(resp.Error.Message, `"`+space+`"`) {
			t.Fatalf("paused %s %s message = %q", space, method, resp.Error.Message)
		}
	}
}

func assertPausedIsolationAndResume(t *testing.T, proxy *chrome.Proxy, connA *rawCDPConn) {
	t.Helper()
	if resp := connA.call("Page.captureScreenshot", nil); resp.Error != nil {
		t.Fatalf("paused Space A read-only Page.captureScreenshot error = %+v", resp.Error)
	}
	if code := httpPutJSON(t, "http://"+proxy.Addr()+"/spaces/a/json/new", nil); code != http.StatusLocked {
		t.Fatalf("paused Space A PUT /json/new status = %d, want 423", code)
	}
	if err := proxy.SetAgentPaused("a", false); err != nil {
		t.Fatalf("SetAgentPaused(a, false) error = %v", err)
	}
	if resp := connA.call("Page.navigate", map[string]any{"url": "https://resumed.example"}); resp.Error != nil {
		t.Fatalf("resumed Space A Page.navigate error = %+v", resp.Error)
	}
	if resp := connA.call("Runtime.evaluate", map[string]any{"expression": "1+1"}); resp.Error != nil {
		t.Fatalf("resumed Space A Runtime.evaluate error = %+v", resp.Error)
	}
}
