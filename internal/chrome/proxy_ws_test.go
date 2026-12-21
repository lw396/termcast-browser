package chrome_test

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/coder/websocket"
)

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

	connA := dialRawCDP(t, fmt.Sprintf("ws://%s/spaces/a/devtools/browser/fake-browser-id", proxy.Addr()))
	idA := mustCreateTargetID(t, connA, "https://a.example")

	assertFocusMethodsIntercepted(t, connA, idA)
	assertHTTPActivateIntercepted(t, "http://"+proxy.Addr(), idA)
	assertUpstreamNoFocusLeak(t, upstream)
	assertPageWSACL(t, proxy.Addr(), idA)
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

func assertUpstreamNoFocusLeak(t *testing.T, upstream *fakeUpstreamCDP) {
	t.Helper()
	upstream.mu.Lock()
	activated := append([]string(nil), upstream.activatedIDs...)
	brought := append([]string(nil), upstream.broughtToFront...)
	upstream.mu.Unlock()
	if len(activated) != 0 || len(brought) != 0 {
		t.Fatalf("focus methods leaked upstream: activated=%v broughtToFront=%v", activated, brought)
	}
}

func assertPageWSACL(t *testing.T, proxyAddr, ownTargetID string) {
	t.Helper()
	pageA := dialRawCDP(t, fmt.Sprintf("ws://%s/spaces/a/devtools/page/%s", proxyAddr, ownTargetID))
	if resp := pageA.call("Page.bringToFront", nil); resp.Error != nil || string(resp.Result) != "{}" {
		t.Fatalf("page WS Page.bringToFront = (result=%s, err=%+v), want result={}", string(resp.Result), resp.Error)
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
	if resp == nil || resp.StatusCode != http.StatusNotFound {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("dial %s status = %d (err=%v), want 404", wsURL, status, err)
	}
}
