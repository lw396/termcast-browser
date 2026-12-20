package protocol

import (
	"strings"
	"testing"
)

func TestControlMessageJSONWireKeys(t *testing.T) {
	orig := ControlMessage{
		Type: MessageTypeWorkspaceState,
		WorkspaceState: &WorkspaceState{
			FocusedPageID: "page-1",
			Pages: []PageSummary{
				{
					PageID:      "page-1",
					Space:       UserSpace,
					Kind:        WorkspaceUser,
					Title:       "Example",
					URL:         "https://example.com",
					AgentPaused: false,
					Width:       1280,
					Height:      800,
				},
			},
		},
	}

	raw, err := orig.Marshal()
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	wire := string(raw)
	for _, want := range []string{`"type":"workspace_state"`, `"focused_page_id":"page-1"`, `"page_id":"page-1"`} {
		if !strings.Contains(wire, want) {
			t.Fatalf("wire JSON %s missing %s", wire, want)
		}
	}
	if strings.Contains(wire, `"agent_paused"`) {
		t.Fatalf("omitzero bool agent_paused=false should be omitted in %s", wire)
	}

	got, err := UnmarshalControlMessage(raw)
	if err != nil {
		t.Fatalf("UnmarshalControlMessage() error = %v", err)
	}
	if got.WorkspaceState == nil || len(got.WorkspaceState.Pages) != 1 || got.WorkspaceState.Pages[0] != orig.WorkspaceState.Pages[0] {
		t.Fatalf("round-trip mismatch: got %+v, want %+v", got.WorkspaceState, orig.WorkspaceState)
	}
}

func TestWorkspaceStateQueries(t *testing.T) {
	state := WorkspaceState{
		FocusedPageID: "a1",
		Pages: []PageSummary{
			{PageID: "u1", Kind: WorkspaceUser, Title: "User"},
			{PageID: "a1", Kind: WorkspaceAgent, Title: "Default Agent", AgentPaused: true},
			{PageID: "a2", Space: "research", Kind: WorkspaceAgent, Title: "Research", AgentPaused: false},
		},
	}

	if got := state.Pages[0].EffectiveSpace(); got != UserSpace {
		t.Fatalf("user EffectiveSpace() = %q, want %q", got, UserSpace)
	}
	if got := state.Pages[1].EffectiveSpace(); got != DefaultAgentSpace {
		t.Fatalf("empty agent EffectiveSpace() = %q, want %q", got, DefaultAgentSpace)
	}
	if got := state.Pages[2].EffectiveSpace(); got != "research" {
		t.Fatalf("named agent EffectiveSpace() = %q, want research", got)
	}

	focused, ok := state.FocusedPage()
	if !ok || focused.PageID != "a1" {
		t.Fatalf("FocusedPage() = (%+v, %v), want a1", focused, ok)
	}
	if _, ok := (WorkspaceState{}).FocusedPage(); ok {
		t.Fatal("empty WorkspaceState.FocusedPage() = true, want false")
	}

	if got := state.AdjacentPageID(1); got != "a2" {
		t.Fatalf("AdjacentPageID(+1) = %q, want a2", got)
	}
	if got := state.AdjacentPageID(-1); got != "u1" {
		t.Fatalf("AdjacentPageID(-1) = %q, want u1", got)
	}
	if got := state.AdjacentPageID(2); got != "u1" {
		t.Fatalf("AdjacentPageID(+2 wrap) = %q, want u1", got)
	}
	if got := (WorkspaceState{Pages: state.Pages[:1], FocusedPageID: "u1"}).AdjacentPageID(1); got != "" {
		t.Fatalf("single-page AdjacentPageID(1) = %q, want empty", got)
	}

	if !state.IsSpacePaused("") || !state.IsSpacePaused(DefaultAgentSpace) {
		t.Fatal("IsSpacePaused(default) = false, want true when empty Space page is paused")
	}
	if state.IsSpacePaused("research") || state.IsSpacePaused(UserSpace) {
		t.Fatal("IsSpacePaused(unpaused/user) = true, want false")
	}

	agents := state.AgentPages()
	if len(agents) != 2 || agents[0].PageID != "a1" || agents[1].PageID != "a2" {
		t.Fatalf("AgentPages() = %+v, want [a1 a2]", agents)
	}
}

func TestControlMessagePasteAndClipboardRoundTrip(t *testing.T) {
	pasteMsg := ControlMessage{
		Type:  MessageTypePaste,
		Paste: &PasteEvent{Text: "hello\n世界! <>&\"'"},
	}
	rawPaste, err := pasteMsg.Marshal()
	if err != nil {
		t.Fatalf("Marshal(paste) error = %v", err)
	}
	if !strings.Contains(string(rawPaste), `"type":"paste"`) || strings.Contains(string(rawPaste), `"clipboard"`) {
		t.Fatalf("unexpected paste wire JSON: %s", rawPaste)
	}
	gotPaste, err := UnmarshalControlMessage(rawPaste)
	if err != nil {
		t.Fatalf("UnmarshalControlMessage(paste) error = %v", err)
	}
	if gotPaste.Type != MessageTypePaste || gotPaste.Paste == nil || gotPaste.Paste.Text != pasteMsg.Paste.Text {
		t.Fatalf("paste round-trip = %+v, want %+v", gotPaste, pasteMsg)
	}

	clipMsg := ControlMessage{
		Type:      MessageTypeClipboard,
		Clipboard: &ClipboardEvent{Text: "copied\n中文"},
	}
	rawClip, err := clipMsg.Marshal()
	if err != nil {
		t.Fatalf("Marshal(clipboard) error = %v", err)
	}
	if !strings.Contains(string(rawClip), `"type":"clipboard"`) || strings.Contains(string(rawClip), `"paste"`) {
		t.Fatalf("unexpected clipboard wire JSON: %s", rawClip)
	}
	gotClip, err := UnmarshalControlMessage(rawClip)
	if err != nil {
		t.Fatalf("UnmarshalControlMessage(clipboard) error = %v", err)
	}
	if gotClip.Type != MessageTypeClipboard || gotClip.Clipboard == nil || gotClip.Clipboard.Text != clipMsg.Clipboard.Text {
		t.Fatalf("clipboard round-trip = %+v, want %+v", gotClip, clipMsg)
	}
}

func TestControlMessageZoomRoundTripAndPageSummaryZoom(t *testing.T) {
	for _, action := range []ZoomAction{ZoomIn, ZoomOut, ZoomReset} {
		orig := ControlMessage{
			Type: MessageTypeZoom,
			Zoom: &ZoomEvent{Action: action},
		}
		raw, err := orig.Marshal()
		if err != nil {
			t.Fatalf("Marshal(zoom %q) error = %v", action, err)
		}
		got, err := UnmarshalControlMessage(raw)
		if err != nil {
			t.Fatalf("UnmarshalControlMessage(zoom %q) error = %v", action, err)
		}
		if got.Type != MessageTypeZoom || got.Zoom == nil || got.Zoom.Action != action {
			t.Fatalf("round-trip zoom = %+v, want action %q", got, action)
		}
	}

	stateMsg := ControlMessage{
		Type: MessageTypeWorkspaceState,
		WorkspaceState: &WorkspaceState{
			FocusedPageID: "u1",
			Pages: []PageSummary{
				{PageID: "u1", Kind: WorkspaceUser, Width: 400, Height: 220, Zoom: 1.25},
				{PageID: "a1", Kind: WorkspaceAgent, Width: 1200, Height: 600},
			},
		},
	}
	raw, err := stateMsg.Marshal()
	if err != nil {
		t.Fatalf("Marshal(state) error = %v", err)
	}
	if !strings.Contains(string(raw), `"zoom":1.25`) {
		t.Fatalf("wire JSON %s missing zoom:1.25", string(raw))
	}
	got, err := UnmarshalControlMessage(raw)
	if err != nil {
		t.Fatalf("UnmarshalControlMessage(state) error = %v", err)
	}
	if got.WorkspaceState.Pages[0].Zoom != 1.25 || got.WorkspaceState.Pages[1].Zoom != 0 {
		t.Fatalf("round-trip page zoom = %+v, want [1.25, 0]", got.WorkspaceState.Pages)
	}
}

func TestRequestKeyFrameControlMessageRoundTrip(t *testing.T) {
	orig := ControlMessage{
		Type:            MessageTypeRequestKeyFrame,
		RequestKeyFrame: &KeyFrameRequest{Reason: "stream_reset"},
	}
	raw, err := orig.Marshal()
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	wire := string(raw)
	if !strings.Contains(wire, `"type":"request_keyframe"`) || !strings.Contains(wire, `"reason":"stream_reset"`) {
		t.Fatalf("unexpected wire JSON: %s", wire)
	}
	got, err := UnmarshalControlMessage(raw)
	if err != nil {
		t.Fatalf("UnmarshalControlMessage() error = %v", err)
	}
	if got.Type != MessageTypeRequestKeyFrame || got.RequestKeyFrame == nil || got.RequestKeyFrame.Reason != "stream_reset" {
		t.Fatalf("got = %+v, want %+v", got, orig)
	}

	minimal, err := UnmarshalControlMessage([]byte(`{"type":"request_keyframe"}`))
	if err != nil {
		t.Fatalf("UnmarshalControlMessage(minimal) error = %v", err)
	}
	if minimal.Type != MessageTypeRequestKeyFrame || minimal.RequestKeyFrame != nil {
		t.Fatalf("minimal = %+v, want type=request_keyframe and nil payload", minimal)
	}
}

func TestSessionPreemptedControlMessageRoundTrip(t *testing.T) {
	orig := ControlMessage{
		Type: MessageTypeSessionPreempted,
	}
	raw, err := orig.Marshal()
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if string(raw) != `{"type":"session_preempted"}` {
		t.Fatalf("wire JSON = %s, want {\"type\":\"session_preempted\"}", raw)
	}
	got, err := UnmarshalControlMessage(raw)
	if err != nil {
		t.Fatalf("UnmarshalControlMessage() error = %v", err)
	}
	if got.Type != MessageTypeSessionPreempted {
		t.Fatalf("got.Type = %q, want %q", got.Type, MessageTypeSessionPreempted)
	}
}
