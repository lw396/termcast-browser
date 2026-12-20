package chrome_test

import (
	"context"
	"fmt"
	"image/color"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/protocol"
)

func TestClientMultiTabNavigationAndHistoryRealChromium(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome multi-tab CDP test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	srv := newMultiPageColorServer(t)
	client := startRealChromiumClient(t, ctx, "")
	stateCh, unsub := client.WatchState()
	defer unsub()
	waiter := stateWaiter{client: client, ch: stateCh}

	tab1 := client.FocusedPageID()
	exerciseHistoryNavigation(t, ctx, navTestEnv{client: client, waiter: waiter, baseURL: srv.URL, tab1: tab1})
	exerciseMultiTabLifecycle(t, ctx, navTestEnv{client: client, waiter: waiter, baseURL: srv.URL, tab1: tab1})
}

func TestClientConnectDiscoversAllUserTabsAndPreservesFocus(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	srv := startFakeLifecycleCDPServer(t, []fakeCDPTarget{
		{TargetID: "page-1", Type: "page", Title: "One", URL: "https://one.test"},
		{TargetID: "page-agent", Type: "page", Title: "Agent", URL: "https://agent.test"},
		{TargetID: "page-2", Type: "page", Title: "Two", URL: "https://two.test"},
		{TargetID: "sw-1", Type: "service_worker", URL: "https://one.test/sw.js"},
	}, nil)
	defer srv.Close()

	proxy := chrome.NewProxy(chrome.ProxyConfig{})
	proxy.RegisterAgentPage("agent", protocol.PageSummary{
		PageID: "page-agent",
		Title:  "Agent",
		URL:    "https://agent.test",
	})
	client := chrome.NewClientWithConfig(chrome.ClientConfig{
		CDPAddr:        "ws" + strings.TrimPrefix(srv.URL, "http"),
		Proxy:          proxy,
		PreferredFocus: "page-2",
	})
	t.Cleanup(func() { _ = client.Close() })

	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}

	state := client.WorkspaceState()
	if state.FocusedPageID != "page-2" {
		t.Fatalf("FocusedPageID = %q, want page-2", state.FocusedPageID)
	}
	var userPages []string
	for _, p := range state.Pages {
		if p.Kind == protocol.WorkspaceUser {
			userPages = append(userPages, p.PageID)
		}
	}
	if len(userPages) != 2 || !hasPageID(state, "page-1") || !hasPageID(state, "page-2") {
		t.Fatalf("User pages = %v (all=%+v), want both page-1 and page-2", userPages, state.Pages)
	}
}

type navTestEnv struct {
	client  *chrome.Client
	waiter  stateWaiter
	baseURL string
	tab1    string
}

type pageMatch struct {
	pageID      string
	titleSubstr string
	urlSubstr   string
}

func newMultiPageColorServer(t *testing.T) *httptest.Server {
	t.Helper()
	var reloads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/one":
			_, _ = w.Write([]byte(`<!doctype html><html><head><title>Page One</title></head><body style="margin:0;background:#e02020;"></body></html>`))
		case "/two":
			n := reloads.Add(1)
			_, _ = fmt.Fprintf(w, `<!doctype html><html><head><title>Page Two #%d</title></head><body style="margin:0;background:#10c020;"></body></html>`, n)
		case "/three":
			_, _ = w.Write([]byte(`<!doctype html><html><head><title>Page Three</title></head><body style="margin:0;background:#2040e0;"></body></html>`))
		default:
			_, _ = w.Write([]byte(`<!doctype html><html><head><title>Home</title></head><body></body></html>`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func exerciseHistoryNavigation(t *testing.T, ctx context.Context, env navTestEnv) {
	t.Helper()
	if err := env.client.Navigate(ctx, env.baseURL+"/one"); err != nil {
		t.Fatalf("Navigate(/one) error = %v", err)
	}
	waitForWorkspaceState(t, env.waiter, func(s protocol.WorkspaceState) bool {
		return focusedPageMatches(s, pageMatch{env.tab1, "Page One", "/one"})
	})
	if err := env.client.Navigate(ctx, env.baseURL+"/two"); err != nil {
		t.Fatalf("Navigate(/two) error = %v", err)
	}
	waitForWorkspaceState(t, env.waiter, func(s protocol.WorkspaceState) bool {
		return focusedPageMatches(s, pageMatch{env.tab1, "Page Two #1", "/two"})
	})
	if err := env.client.Reload(ctx); err != nil {
		t.Fatalf("Reload() error = %v", err)
	}
	waitForWorkspaceState(t, env.waiter, func(s protocol.WorkspaceState) bool {
		return focusedPageMatches(s, pageMatch{env.tab1, "Page Two #2", "/two"})
	})
	if err := env.client.Back(ctx); err != nil {
		t.Fatalf("Back() error = %v", err)
	}
	waitForWorkspaceState(t, env.waiter, func(s protocol.WorkspaceState) bool {
		return focusedPageMatches(s, pageMatch{env.tab1, "Page One", "/one"})
	})
	if err := env.client.Forward(ctx); err != nil {
		t.Fatalf("Forward() error = %v", err)
	}
	waitForWorkspaceState(t, env.waiter, func(s protocol.WorkspaceState) bool {
		return focusedPageMatches(s, pageMatch{env.tab1, "Page Two", "/two"})
	})
}

func exerciseMultiTabLifecycle(t *testing.T, ctx context.Context, env navTestEnv) {
	t.Helper()
	tab2, err := env.client.NewTab(ctx, env.baseURL+"/three")
	if err != nil {
		t.Fatalf("NewTab(/three) error = %v", err)
	}
	waitForWorkspaceState(t, env.waiter, func(s protocol.WorkspaceState) bool {
		return len(s.Pages) == 2 && focusedPageMatches(s, pageMatch{tab2, "Page Three", "/three"})
	})
	waitForColorFrame(t, ctx, func() (chrome.CapturedFrame, error) {
		return env.client.CaptureScreenshot(ctx)
	}, func(c color.RGBA) bool { return c.R < 80 && c.G < 110 && c.B > 170 })

	if err := env.client.SelectPage(ctx, env.tab1); err != nil {
		t.Fatalf("SelectPage(tab1) error = %v", err)
	}
	waitForColorFrame(t, ctx, func() (chrome.CapturedFrame, error) {
		return env.client.CaptureScreenshot(ctx)
	}, func(c color.RGBA) bool { return c.R < 80 && c.G > 150 && c.B < 80 })

	if err := env.client.CloseTab(ctx, tab2); err != nil {
		t.Fatalf("CloseTab(tab2) error = %v", err)
	}
	waitForWorkspaceState(t, env.waiter, func(s protocol.WorkspaceState) bool {
		return len(s.Pages) == 1 && s.FocusedPageID == env.tab1
	})
	if err := env.client.CloseTab(ctx, env.tab1); err != nil {
		t.Fatalf("CloseTab(last tab) error = %v", err)
	}
	waitForWorkspaceState(t, env.waiter, func(s protocol.WorkspaceState) bool {
		return len(s.Pages) == 1 && s.FocusedPageID != "" && s.FocusedPageID != env.tab1
	})
}

func focusedPageMatches(s protocol.WorkspaceState, want pageMatch) bool {
	if s.FocusedPageID != want.pageID {
		return false
	}
	for _, p := range s.Pages {
		if p.PageID == want.pageID {
			return strings.Contains(p.Title, want.titleSubstr) && strings.Contains(p.URL, want.urlSubstr)
		}
	}
	return false
}
