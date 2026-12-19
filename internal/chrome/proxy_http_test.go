package chrome_test

import (
	json "encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"testing"
)

func httpGetJSON(t *testing.T, url string, dst any) int {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s error = %v", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s body error = %v", url, err)
	}
	if resp.StatusCode == http.StatusOK && dst != nil {
		if err := json.Unmarshal(body, dst); err != nil {
			t.Fatalf("decode %s json %q error = %v", url, string(body), err)
		}
	}
	return resp.StatusCode
}

func httpPutJSON(t *testing.T, url string, dst any) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, url, nil)
	if err != nil {
		t.Fatalf("NewRequest PUT %s error = %v", url, err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT %s error = %v", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s body error = %v", url, err)
	}
	if resp.StatusCode == http.StatusOK && dst != nil {
		if err := json.Unmarshal(body, dst); err != nil {
			t.Fatalf("decode %s json %q error = %v", url, string(body), err)
		}
	}
	return resp.StatusCode
}

func TestProxyHTTPDiscoveryRewritesVersionAndHidesUserPages(t *testing.T) {
	upstream := newFakeUpstreamCDP(t)
	upstream.addTarget(fakeTarget{ID: "user-tab-1", Title: "Bank", URL: "https://bank.example"})

	proxy := startTestProxy(t, upstream.addr())
	proxy.RegisterUserPage("user-tab-1")
	base := "http://" + proxy.Addr()

	assertVersionWS(t, base+"/json/version", fmt.Sprintf("ws://%s/devtools/browser/fake-browser-id", proxy.Addr()))
	assertVersionWS(t, base+"/spaces/a/json/version", fmt.Sprintf("ws://%s/spaces/a/devtools/browser/fake-browser-id", proxy.Addr()))

	var initialList []map[string]any
	if code := httpGetJSON(t, base+"/json/list", &initialList); code != http.StatusOK {
		t.Fatalf("GET /json/list status = %d, want 200", code)
	}
	if len(initialList) != 0 {
		t.Fatalf("default /json/list exposed %d targets (%v), want User Space hidden", len(initialList), initialList)
	}
	if code := httpGetJSON(t, base+"/spaces/user/json/list", nil); code != http.StatusBadRequest {
		t.Fatalf("GET /spaces/user/json/list status = %d, want 400", code)
	}
}

func TestProxyHTTPNewListAndCloseIsolateSpaces(t *testing.T) {
	upstream := newFakeUpstreamCDP(t)
	upstream.addTarget(fakeTarget{ID: "user-tab-1", Title: "Bank", URL: "https://bank.example"})

	proxy := startTestProxy(t, upstream.addr())
	proxy.RegisterUserPage("user-tab-1")
	base := "http://" + proxy.Addr()

	idA := mustHTTPNewTarget(t, proxy.Addr(), newTargetSpec{spacePrefix: "/spaces/a", targetURL: "https://a.example"})
	idB := mustHTTPNewTarget(t, proxy.Addr(), newTargetSpec{spacePrefix: "/spaces/b", targetURL: "https://b.example"})

	assertHTTPListIDs(t, base+"/spaces/a/json/list", idA)
	assertHTTPListIDs(t, base+"/spaces/b/json", idB)
	assertHTTPListIDs(t, base+"/json/list")

	if code := httpGetJSON(t, base+"/spaces/a/json/close/"+idB, nil); code != http.StatusNotFound {
		t.Fatalf("space a closing space b target status = %d, want 404", code)
	}
	if code := httpGetJSON(t, base+"/spaces/a/json/close/user-tab-1", nil); code != http.StatusNotFound {
		t.Fatalf("space a closing user target status = %d, want 404", code)
	}
	if code := httpGetJSON(t, base+"/spaces/a/json/close/"+idA, nil); code != http.StatusOK {
		t.Fatalf("space a closing own target status = %d, want 200", code)
	}
	assertHTTPListIDs(t, base+"/spaces/a/json/list")
}

func assertVersionWS(t *testing.T, versionURL, wantWS string) {
	t.Helper()
	var version map[string]string
	if code := httpGetJSON(t, versionURL, &version); code != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200", versionURL, code)
	}
	if version["webSocketDebuggerUrl"] != wantWS {
		t.Fatalf("webSocketDebuggerUrl = %q, want %q", version["webSocketDebuggerUrl"], wantWS)
	}
}

type newTargetSpec struct {
	spacePrefix string
	targetURL   string
}

func mustHTTPNewTarget(t *testing.T, proxyAddr string, spec newTargetSpec) string {
	t.Helper()
	newURL := fmt.Sprintf("http://%s%s/json/new?%s", proxyAddr, spec.spacePrefix, spec.targetURL)
	var created map[string]any
	if code := httpPutJSON(t, newURL, &created); code != http.StatusOK {
		t.Fatalf("PUT %s status = %d, want 200", newURL, code)
	}
	id, _ := created["id"].(string)
	wantWS := fmt.Sprintf("ws://%s%s/devtools/page/%s", proxyAddr, spec.spacePrefix, id)
	if created["webSocketDebuggerUrl"] != wantWS {
		t.Fatalf("page ws = %q, want %q", created["webSocketDebuggerUrl"], wantWS)
	}
	return id
}

func assertHTTPListIDs(t *testing.T, listURL string, wantIDs ...string) {
	t.Helper()
	var items []map[string]any
	if code := httpGetJSON(t, listURL, &items); code != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200", listURL, code)
	}
	if len(items) != len(wantIDs) {
		t.Fatalf("GET %s returned %v, want %v", listURL, items, wantIDs)
	}
	for i, want := range wantIDs {
		if items[i]["id"] != want {
			t.Fatalf("GET %s[%d] id = %v, want %q", listURL, i, items[i]["id"], want)
		}
	}
}
