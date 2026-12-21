package term_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/term"
)

func TestTopBarTwoRowMultiTabAndWindowTitleSync(t *testing.T) {
	var out bytes.Buffer
	bar := term.NewTopBar(&out)
	bar.SetState(protocol.WorkspaceState{
		FocusedPageID: "p2",
		Pages: []protocol.PageSummary{
			{PageID: "p1", Space: "user", Kind: protocol.WorkspaceUser, Title: "Alpha", URL: "https://alpha.test"},
			{PageID: "p2", Space: "user", Kind: protocol.WorkspaceUser, Title: "Beta 页", URL: "https://beta.test/path"},
			{PageID: "p3", Space: "coder", Kind: protocol.WorkspaceAgent, Title: "Agent Task", URL: "https://agent.test", AgentPaused: true},
		},
	})

	bar.SetWidth(100)
	if err := bar.Render(); err != nil {
		t.Fatalf("Render() error = %v", err)
	}

	raw := out.String()
	if !strings.HasPrefix(raw, "\x1b[?2026h") || !strings.HasSuffix(raw, "\x1b[?2026l") {
		t.Fatalf("Render() output missing synchronized output wrapper: %q", raw)
	}
	for _, want := range []string{
		"\x1b[1;1H", "\x1b[2;1H", "\x1b]2;Beta 页\x1b\\",
		"‹", "›", "↻", "Alpha", "Beta 页", "coder ·", "https://beta.test/path", "\x1b[?25l",
	} {
		if !strings.Contains(raw, want) {
			t.Fatalf("Render() output missing %q in %q", want, raw)
		}
	}

	out.Reset()
	if err := bar.Render(); err != nil {
		t.Fatalf("second Render() error = %v", err)
	}
	if strings.Contains(out.String(), "\x1b]2;") {
		t.Fatalf("unchanged title should not re-emit OSC 2: %q", out.String())
	}
}

func TestTopBarRow1KeepsRightSafeZoneClearForOverlayControls(t *testing.T) {
	var out bytes.Buffer
	bar := term.NewTopBar(&out)
	bar.SetTheme(term.NewTheme(term.TerminalColors{
		BG:    term.RGB{R: 247, G: 248, B: 250},
		HasBG: true,
		FG:    term.RGB{R: 32, G: 33, B: 36},
		HasFG: true,
	}))
	bar.SetState(protocol.WorkspaceState{
		FocusedPageID: "p1",
		Pages: []protocol.PageSummary{
			{PageID: "p1", Space: "user", Kind: protocol.WorkspaceUser, Title: "Google", URL: "https://www.google.com"},
			{PageID: "p2", Space: "user", Kind: protocol.WorkspaceUser, Title: "Docs", URL: "https://docs.test"},
			{PageID: "p3", Space: "user", Kind: protocol.WorkspaceUser, Title: "GitHub", URL: "https://github.com"},
			{PageID: "p4", Space: "user", Kind: protocol.WorkspaceUser, Title: "News", URL: "https://news.test"},
		},
	})

	bar.SetWidth(100)
	if err := bar.Render(); err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	raw := out.String()
	if !strings.Contains(raw, "Google") || !strings.Contains(raw, ";49;") {
		t.Fatalf("expected adaptive light theme bar with Google, got %q", raw)
	}
	// Rightmost 16 columns on row 1 must have no clickable controls so host overlays (e.g. Rex) never block them.
	for col := 85; col <= 100; col++ {
		if got := bar.HitTest(col, 1); got.Kind != term.TopBarActionNone {
			t.Fatalf("HitTest(%d, 1) = %+v, want TopBarActionNone in row-1 right safe zone", col, got)
		}
	}
	var foundNew bool
	for col := 1; col <= 84; col++ {
		if bar.HitTest(col, 1).Kind == term.TopBarActionNewTab {
			foundNew = true
			break
		}
	}
	if !foundNew {
		t.Fatal("expected clickable inline + button on row 1 outside right safe zone")
	}
}

func TestTopBarMultiAgentSpaceRendering(t *testing.T) {
	var out bytes.Buffer
	bar := term.NewTopBar(&out)
	bar.SetState(protocol.WorkspaceState{
		FocusedPageID: "a1",
		Pages: []protocol.PageSummary{
			{PageID: "u1", Space: "user", Kind: protocol.WorkspaceUser, Title: "Docs", URL: "https://user.test"},
			{PageID: "a1", Space: "agent", Kind: protocol.WorkspaceAgent, Title: "Task 1", URL: "https://a1.test", AgentPaused: false},
			{PageID: "a2", Space: "research", Kind: protocol.WorkspaceAgent, Title: "Task 2", URL: "https://a2.test", AgentPaused: true},
		},
	})

	bar.SetWidth(100)
	if err := bar.Render(); err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	rendered := out.String()
	for _, want := range []string{"Docs", "agent · Task 1", "research · Task 2", "● LIVE"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered topbar missing %q: %q", want, rendered)
		}
	}

	var foundLiveToggle bool
	for col := 1; col <= 100; col++ {
		act := bar.HitTest(col, 2)
		if act.Kind == term.TopBarActionTogglePause && act.Space == "agent" {
			foundLiveToggle = true
			break
		}
	}
	if !foundLiveToggle {
		t.Fatal("expected clickable TogglePause badge for live Agent Space on row 2")
	}
}

func TestTopBarRendersAndClearsToastOnRow2(t *testing.T) {
	var out bytes.Buffer
	bar := term.NewTopBar(&out)
	bar.SetWidth(90)
	bar.SetState(protocol.WorkspaceState{
		FocusedPageID: "a1",
		Pages: []protocol.PageSummary{
			{PageID: "a1", Space: "agent", Kind: protocol.WorkspaceAgent, Title: "Agent", URL: "https://example.com/work"},
		},
	})

	bar.SetToast("Ctrl+Q to quit", true)
	if err := bar.Render(); err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	rendered := out.String()
	if !strings.Contains(rendered, "Ctrl+Q to quit") {
		t.Fatalf("expected toast text in render, got %q", rendered)
	}
	if !strings.Contains(rendered, "LIVE") {
		t.Fatalf("expected agent badge alongside toast at width 90, got %q", rendered)
	}
	if act := bar.HitTest(20, 2); act.Kind != term.TopBarActionFocusAddress {
		t.Fatalf("HitTest(address) = %+v, want FocusAddress", act)
	}
	if act := bar.HitTest(86, 2); act.Kind != term.TopBarActionTogglePause {
		t.Fatalf("HitTest(badge) = %+v, want TogglePause", act)
	}

	bar.ClearToast()
	out.Reset()
	if err := bar.Render(); err != nil {
		t.Fatalf("Render() after ClearToast error = %v", err)
	}
	if strings.Contains(out.String(), "Ctrl+Q to quit") {
		t.Fatalf("toast persisted after ClearToast: %q", out.String())
	}
}

func TestTopBarTruncatesLongWindowTitle(t *testing.T) {
	var out bytes.Buffer
	bar := term.NewTopBar(&out)
	bar.SetWidth(120)
	longTitle := "GitHub - lw396/pi-agent-action: GitHub Action that runs the pi coding agent on issues and pull requests"
	bar.SetState(protocol.WorkspaceState{
		FocusedPageID: "p1",
		Pages: []protocol.PageSummary{
			{PageID: "p1", Space: "user", Kind: protocol.WorkspaceUser, Title: longTitle, URL: "https://github.com/lw396/pi-agent-action"},
		},
	})
	if err := bar.Render(); err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	want := "\x1b]2;GitHub - lw396/pi-agent-action: Git…\x1b\\"
	if !strings.Contains(out.String(), want) {
		t.Fatalf("Render() output missing truncated OSC 2 %q in %q", want, out.String())
	}
}
