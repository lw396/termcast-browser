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

func TestTopBarURLNormalization(t *testing.T) {
	bar := term.NewTopBar(&bytes.Buffer{})

	cases := []struct {
		input string
		want  string
	}{
		{input: "http://127.0.0.1:9000/a", want: "http://127.0.0.1:9000/a"},
		{input: "127.0.0.1:8080/test", want: "http://127.0.0.1:8080/test"},
		{input: "localhost:3000", want: "http://localhost:3000"},
		{input: "about:blank", want: "about:blank"},
		{input: "golang.org", want: "https://golang.org"},
	}
	for _, tc := range cases {
		bar.SetFocus(term.FocusAddressBar)
		bar.InsertText(tc.input)
		res := bar.HandleAddressKey(protocol.KeyEvent{Action: protocol.KeyDown, Key: "Enter"})
		if !res.Submitted || res.SubmitURL != tc.want {
			t.Fatalf("submit(%q) = %+v, want %q", tc.input, res, tc.want)
		}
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
