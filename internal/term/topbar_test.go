package term_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/term"
)

func TestTopBarHitTestingTabsOnRow1AndNavAddressOnRow2(t *testing.T) {
	var out bytes.Buffer
	bar := term.NewTopBar(&out)
	bar.SetState(protocol.WorkspaceState{
		FocusedPageID: "p1",
		Pages: []protocol.PageSummary{
			{PageID: "p1", Space: "user", Kind: protocol.WorkspaceUser, Title: "One", URL: "https://one.test"},
			{PageID: "p2", Space: "user", Kind: protocol.WorkspaceUser, Title: "Two", URL: "https://two.test"},
		},
	})
	bar.SetWidth(80)
	if err := bar.Render(); err != nil {
		t.Fatalf("Render() error = %v", err)
	}

	navChecks := []struct {
		col, row int
		want     term.TopBarActionKind
	}{
		{2, 2, term.TopBarActionBack},
		{5, 2, term.TopBarActionForward},
		{8, 2, term.TopBarActionReload},
		{40, 2, term.TopBarActionFocusAddress},
		{40, 3, term.TopBarActionNone},
	}
	for _, tc := range navChecks {
		if got := bar.HitTest(tc.col, tc.row); got.Kind != tc.want {
			t.Fatalf("HitTest(%d, %d) = %+v, want %v", tc.col, tc.row, got, tc.want)
		}
	}

	assertRow1MultiTabHitRegions(t, bar, 80)
}

func assertRow1MultiTabHitRegions(t *testing.T, bar *term.TopBar, cols int) {
	t.Helper()
	var sel1, close1, sel2, close2, newTab bool
	for col := 1; col <= cols; col++ {
		act := bar.HitTest(col, 1)
		switch act.Kind {
		case term.TopBarActionSelectTab:
			sel1 = sel1 || act.PageID == "p1"
			sel2 = sel2 || act.PageID == "p2"
		case term.TopBarActionCloseTab:
			close1 = close1 || act.PageID == "p1"
			close2 = close2 || act.PageID == "p2"
		case term.TopBarActionNewTab:
			newTab = true
		}
	}
	if !sel1 || !close1 || !sel2 || !close2 || !newTab {
		t.Fatalf("row 1 hit regions incomplete: sel1=%v close1=%v sel2=%v close2=%v new=%v",
			sel1, close1, sel2, close2, newTab)
	}
}

func TestTopBarAgentSpacePauseBadgeHitTest(t *testing.T) {
	var out bytes.Buffer
	bar := term.NewTopBar(&out)
	bar.SetState(protocol.WorkspaceState{
		FocusedPageID: "a1",
		Pages: []protocol.PageSummary{
			{PageID: "a1", Space: "research", Kind: protocol.WorkspaceAgent, Title: "Docs", URL: "https://docs.test", AgentPaused: true},
		},
	})
	bar.SetWidth(80)
	if err := bar.Render(); err != nil {
		t.Fatalf("Render() error = %v", err)
	}

	var foundPause bool
	for col := 1; col <= 80; col++ {
		act := bar.HitTest(col, 2)
		if act.Kind == term.TopBarActionTogglePause && act.Space == "research" {
			foundPause = true
			break
		}
	}
	if !foundPause {
		t.Fatalf("expected row 2 TogglePause hit region for agent space, rendered=%q", out.String())
	}
}

func TestTopBarAddressBarEditingCJKAndSubmitCancel(t *testing.T) {
	var out bytes.Buffer
	bar := term.NewTopBar(&out)
	bar.SetState(protocol.WorkspaceState{
		FocusedPageID: "p1",
		Pages: []protocol.PageSummary{
			{PageID: "p1", Space: "user", Kind: protocol.WorkspaceUser, Title: "Init", URL: "http://127.0.0.1:8080/start"},
		},
	})

	bar.SetFocus(term.FocusAddressBar)
	if bar.Focus() != term.FocusAddressBar {
		t.Fatalf("Focus() = %v, want FocusAddressBar", bar.Focus())
	}
	exerciseCJKEditing(t, bar)

	out.Reset()
	bar.SetWidth(80)
	if err := bar.Render(); err != nil {
		t.Fatalf("Render(FocusAddressBar) error = %v", err)
	}
	rendered := out.String()
	if !strings.Contains(rendered, "\x1b[?25h") || !strings.Contains(rendered, "\x1b[2;") {
		t.Fatalf("expected visible row-2 cursor in FocusAddressBar, got %q", rendered)
	}
	if got := bar.HitTest(78, 2); got.Kind != term.TopBarActionCancelAddress {
		t.Fatalf("HitTest(78, 2) = %+v, want TopBarActionCancelAddress", got)
	}

	cancel := bar.HandleAddressKey(protocol.KeyEvent{Action: protocol.KeyDown, Key: "Escape"})
	if !cancel.Canceled || cancel.Submitted || bar.Focus() != term.FocusCanvas || bar.EditText() != "http://127.0.0.1:8080/start" {
		t.Fatalf("Escape result = %+v focus=%v edit=%q", cancel, bar.Focus(), bar.EditText())
	}

	bar.SetFocus(term.FocusAddressBar)
	bar.InsertText("example.com/中文")
	submit := bar.HandleAddressKey(protocol.KeyEvent{Action: protocol.KeyDown, Key: "Enter", Text: "\r"})
	if !submit.Submitted || submit.SubmitURL != "https://example.com/中文" || bar.Focus() != term.FocusCanvas {
		t.Fatalf("Enter result = %+v focus=%v, want Submitted https://example.com/中文", submit, bar.Focus())
	}
}

func exerciseCJKEditing(t *testing.T, bar *term.TopBar) {
	t.Helper()
	if res := bar.HandleAddressKey(protocol.KeyEvent{Action: protocol.KeyDown, Key: "e", Text: "e"}); !res.Changed || res.Submitted || res.Canceled {
		t.Fatalf("first char result = %+v", res)
	}
	if upRes := bar.HandleAddressKey(protocol.KeyEvent{Action: protocol.KeyUp, Key: "e"}); upRes.Changed || upRes.Submitted || upRes.Canceled {
		t.Fatalf("KeyUp result = %+v, want no-op", upRes)
	}
	bar.InsertText("xample.com/中文")
	if got := bar.EditText(); got != "example.com/中文" {
		t.Fatalf("EditText() = %q, want %q", got, "example.com/中文")
	}
	bar.HandleAddressKey(protocol.KeyEvent{Action: protocol.KeyDown, Key: "ArrowLeft"})
	bar.InsertText("测")
	if got := bar.EditText(); got != "example.com/中测文" {
		t.Fatalf("EditText() after mid-insert = %q, want %q", got, "example.com/中测文")
	}
	bar.HandleAddressKey(protocol.KeyEvent{Action: protocol.KeyDown, Key: "Backspace"})
	if got := bar.EditText(); got != "example.com/中文" {
		t.Fatalf("EditText() after Backspace = %q, want %q", got, "example.com/中文")
	}
}

func TestTopBarPendingURLPersistsUntilNavigationConfirms(t *testing.T) {
	var out bytes.Buffer
	bar := term.NewTopBar(&out)
	bar.SetWidth(80)
	bar.SetState(protocol.WorkspaceState{
		FocusedPageID: "u1",
		Pages: []protocol.PageSummary{
			{PageID: "u1", Space: "user", Kind: protocol.WorkspaceUser, URL: "about:blank"},
		},
	})

	bar.SetFocus(term.FocusAddressBar)
	bar.InsertText("https://google.com")
	bar.HandleAddressKey(protocol.KeyEvent{Action: protocol.KeyDown, Key: "Enter"})
	out.Reset()
	if err := bar.Render(); err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	if !strings.Contains(out.String(), "google.com") {
		t.Fatalf("expected pending host in top bar after submit, got %q", out.String())
	}

	bar.SetState(protocol.WorkspaceState{
		FocusedPageID: "u1",
		Pages: []protocol.PageSummary{
			{PageID: "u1", Space: "user", Kind: protocol.WorkspaceUser, Title: "Google", URL: "https://www.google.com/"},
		},
	})
	out.Reset()
	if err := bar.Render(); err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	if !strings.Contains(out.String(), "Google") {
		t.Fatalf("expected confirmed server title in top bar, got %q", out.String())
	}
}

func TestTopBarHitTestInvalidatesOnStateChangeAndCursorSequence(t *testing.T) {
	var out bytes.Buffer
	bar := term.NewTopBar(&out)
	bar.SetWidth(80)
	bar.SetState(protocol.WorkspaceState{
		FocusedPageID: "u1",
		Pages: []protocol.PageSummary{
			{PageID: "u1", Space: protocol.UserSpace, Kind: protocol.WorkspaceUser, Title: "User", URL: "https://user.test"},
		},
	})
	if err := bar.Render(); err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	if bar.CursorSequence() != "" {
		t.Fatalf("CursorSequence() in FocusCanvas = %q, want empty", bar.CursorSequence())
	}

	bar.SetState(protocol.WorkspaceState{
		FocusedPageID: "a1",
		Pages: []protocol.PageSummary{
			{PageID: "a1", Space: protocol.DefaultAgentSpace, Kind: protocol.WorkspaceAgent, Title: "Agent", URL: "https://agent.test"},
		},
	})
	var foundPause bool
	for col := 1; col <= 80; col++ {
		if act := bar.HitTest(col, 2); act.Kind == term.TopBarActionTogglePause {
			foundPause = true
			break
		}
	}
	if !foundPause {
		t.Fatal("HitTest() did not recompute after SetState() without explicit Render()")
	}
	out.Reset()
	if err := bar.Render(); err != nil {
		t.Fatalf("Render() after HitTest() error = %v", err)
	}
	if !strings.Contains(out.String(), "\x1b]2;Agent\x1b\\") {
		t.Fatalf("HitTest() swallowed OSC 2 window title update: %q", out.String())
	}

	bar.SetFocus(term.FocusAddressBar)
	if err := bar.Render(); err != nil {
		t.Fatalf("Render(FocusAddressBar) error = %v", err)
	}
	if seq := bar.CursorSequence(); !strings.HasPrefix(seq, "\x1b[2;") || !strings.HasSuffix(seq, "\x1b[?25h") {
		t.Fatalf("CursorSequence() in FocusAddressBar = %q, want row-2 cursor show sequence", seq)
	}
}

func TestTopBarSettingsButtonBrowseEditAndFocusSettings(t *testing.T) {
	var out bytes.Buffer
	bar := term.NewTopBar(&out)
	bar.SetWidth(80)
	bar.SetState(protocol.WorkspaceState{
		FocusedPageID: "u1",
		Pages: []protocol.PageSummary{
			{PageID: "u1", Space: protocol.UserSpace, Kind: protocol.WorkspaceUser, Title: "Home", URL: "https://home.test"},
		},
	})
	if err := bar.Render(); err != nil {
		t.Fatalf("Render() error = %v", err)
	}

	rendered := out.String()
	if !strings.Contains(rendered, "⚙") {
		t.Fatalf("browse mode TopBar missing ⚙ button: %q", rendered)
	}
	if strings.Contains(rendered, "LOCAL") || strings.Contains(rendered, "SSH") || strings.Contains(rendered, "QUIC") {
		t.Fatalf("TopBar must not render permanent transport badge: %q", rendered)
	}
	if got := bar.HitTest(79, 2); got.Kind != term.TopBarActionToggleSettings {
		t.Fatalf("HitTest(79, 2) = %+v, want TopBarActionToggleSettings", got)
	}
	for _, tc := range []struct {
		col  int
		want term.TopBarActionKind
	}{
		{2, term.TopBarActionBack},
		{5, term.TopBarActionForward},
		{8, term.TopBarActionReload},
		{40, term.TopBarActionFocusAddress},
	} {
		if got := bar.HitTest(tc.col, 2); got.Kind != tc.want {
			t.Fatalf("HitTest(%d, 2) = %+v, want %v", tc.col, got, tc.want)
		}
	}

	// Agent space pause badge coexists with right-aligned ⚙ button.
	bar.SetState(protocol.WorkspaceState{
		FocusedPageID: "a1",
		Pages: []protocol.PageSummary{
			{PageID: "a1", Space: "research", Kind: protocol.WorkspaceAgent, Title: "Docs", URL: "https://docs.test", AgentPaused: true},
		},
	})
	var foundPause, foundSettings bool
	for col := 1; col <= 80; col++ {
		switch act := bar.HitTest(col, 2); act.Kind {
		case term.TopBarActionTogglePause:
			foundPause = foundPause || act.Space == "research"
		case term.TopBarActionToggleSettings:
			foundSettings = true
		}
	}
	if !foundPause || !foundSettings {
		t.Fatalf("agent browse row 2 hit regions: pause=%v settings=%v, want both", foundPause, foundSettings)
	}

	// Edit mode keeps CancelAddress at col 78 while exposing clickable ⚙ button.
	bar.SetFocus(term.FocusAddressBar)
	bar.InsertText("partial-edit")
	if got := bar.HitTest(78, 2); got.Kind != term.TopBarActionCancelAddress {
		t.Fatalf("edit mode HitTest(78, 2) = %+v, want TopBarActionCancelAddress", got)
	}
	var editSettingsCol int
	for col := 1; col <= 80; col++ {
		if bar.HitTest(col, 2).Kind == term.TopBarActionToggleSettings {
			editSettingsCol = col
			break
		}
	}
	if editSettingsCol == 0 {
		t.Fatal("edit mode row 2 missing clickable TopBarActionToggleSettings hit region")
	}

	// Switching to FocusSettings cancels edit buffer and hides cursor.
	out.Reset()
	bar.SetFocus(term.FocusSettings)
	if bar.Focus() != term.FocusSettings {
		t.Fatalf("Focus() = %v, want FocusSettings", bar.Focus())
	}
	if bar.EditText() != "https://docs.test" {
		t.Fatalf("EditText() after FocusSettings = %q, want reset to focused URL", bar.EditText())
	}
	if err := bar.Render(); err != nil {
		t.Fatalf("Render(FocusSettings) error = %v", err)
	}
	if seq := bar.CursorSequence(); seq != "" {
		t.Fatalf("CursorSequence() in FocusSettings = %q, want empty", seq)
	}
	if !strings.Contains(out.String(), "\x1b[?25l") {
		t.Fatalf("Render(FocusSettings) missing hide cursor sequence: %q", out.String())
	}
}
