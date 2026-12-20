package chrome_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/protocol"
)

func TestClientIgnoresAgentSpacePopup(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	pushCh := make(chan map[string]any, 4)
	srv := startFakeLifecycleCDPServer(t, []fakeCDPTarget{
		{TargetID: "page-user", Type: "page", Title: "User", URL: "https://user.test"},
	}, pushCh)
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
	proxy.RegisterAgentPage("agent", protocol.PageSummary{
		PageID: "page-agent",
		URL:    "https://agent.test",
	})
	waitForWorkspaceState(t, stateWaiter{client: client, ch: stateCh}, func(s protocol.WorkspaceState) bool {
		return hasPageID(s, "page-agent")
	})

	pushCh <- map[string]any{
		"method": "Target.targetCreated",
		"params": map[string]any{
			"targetInfo": fakeCDPTarget{
				TargetID: "page-agent-popup", Type: "page", OpenerID: "page-agent", URL: "https://agent.test/popup",
			},
		},
	}
	pushCh <- map[string]any{
		"method": "Target.targetCreated",
		"params": map[string]any{
			"targetInfo": fakeCDPTarget{
				TargetID: "page-user-popup", Type: "page", OpenerID: "page-user", URL: "https://user.test/popup",
			},
		},
	}

	waitForWorkspaceState(t, stateWaiter{client: client, ch: stateCh}, func(s protocol.WorkspaceState) bool {
		return hasPageID(s, "page-user-popup")
	})
	if hasPageID(client.WorkspaceState(), "page-agent-popup") {
		t.Fatalf("agent popup was hijacked into WorkspaceState: %+v", client.WorkspaceState())
	}
}

func TestClientHandlesTargetInfoChangedAndDestroyedEvents(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	pushCh := make(chan map[string]any, 4)
	srv := startFakeLifecycleCDPServer(t, []fakeCDPTarget{
		{TargetID: "page-1", Type: "page", Title: "One", URL: "https://one.test"},
		{TargetID: "page-2", Type: "page", Title: "Two", URL: "https://two.test"},
	}, pushCh)
	defer srv.Close()

	client := chrome.NewClient("ws" + strings.TrimPrefix(srv.URL, "http"))
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}

	stateCh, unsub := client.WatchState()
	defer unsub()
	waiter := stateWaiter{client: client, ch: stateCh}

	pushCh <- map[string]any{
		"method": "Target.targetInfoChanged",
		"params": map[string]any{
			"targetInfo": fakeCDPTarget{
				TargetID: "page-1", Type: "page", Title: "Updated Title", URL: "https://one.test/next",
			},
		},
	}
	waitForWorkspaceState(t, waiter, func(s protocol.WorkspaceState) bool {
		return focusedPageMatches(s, pageMatch{"page-1", "Updated Title", "/next"})
	})

	pushCh <- map[string]any{
		"method": "Target.targetDestroyed",
		"params": map[string]any{"targetId": "page-1"},
	}
	waitForWorkspaceState(t, waiter, func(s protocol.WorkspaceState) bool {
		return len(s.Pages) == 1 && s.FocusedPageID == "page-2"
	})
}
