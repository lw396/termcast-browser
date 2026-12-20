package chrome_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/protocol"
)

func TestClientWorkspaceSyncOrdersUserBeforeAgentAndPrunesClosedAgent(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	srv := startFakeLifecycleCDPServer(t, []fakeCDPTarget{
		{TargetID: "user-1", Type: "page", Title: "User", URL: "https://user.test"},
	}, nil)
	defer srv.Close()

	proxy := chrome.NewProxy(chrome.ProxyConfig{})
	client := chrome.NewClientWithConfig(chrome.ClientConfig{
		CDPAddr: "ws" + strings.TrimPrefix(srv.URL, "http"),
		Proxy:   proxy,
	})
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}

	stateCh, unsub := client.WatchState()
	defer unsub()
	waiter := stateWaiter{client: client, ch: stateCh}

	proxy.RegisterAgentPage("alpha", protocol.PageSummary{
		PageID: "agent-1",
		Title:  "Agent One",
		URL:    "https://agent.test/1",
	})
	waitForWorkspaceState(t, waiter, func(s protocol.WorkspaceState) bool {
		return len(s.Pages) == 2 && s.Pages[0].PageID == "user-1" && s.Pages[1].PageID == "agent-1"
	})

	if err := client.SelectPage(ctx, "agent-1"); err != nil {
		t.Fatalf("SelectPage(agent-1) error = %v", err)
	}
	proxy.UnregisterPage("agent-1")

	waitForWorkspaceState(t, waiter, func(s protocol.WorkspaceState) bool {
		return len(s.Pages) == 1 && s.FocusedPageID == "user-1"
	})
}
