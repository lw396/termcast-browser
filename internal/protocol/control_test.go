package protocol

import (
	json "encoding/json/v2"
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

func TestSessionStatusAndStreamSettingsRoundTripAndCompatibility(t *testing.T) {
	statusMsg := ControlMessage{
		Type: MessageTypeSessionStatus,
		SessionStatus: &SessionStatus{
			Codec:        "h264",
			Encoder:      "libx264",
			Chroma:       "4:4:4",
			BitrateKbps:  4000,
			Quality:      "high",
			CDPProxyAddr: "127.0.0.1:9222",
			ProfileDir:   "/home/user/.local/share/termcast-browser/profile",
		},
	}
	rawStatus, err := statusMsg.Marshal()
	if err != nil {
		t.Fatalf("Marshal(session_status) error = %v", err)
	}
	wire := string(rawStatus)
	for _, want := range []string{
		`"type":"session_status"`,
		`"codec":"h264"`,
		`"encoder":"libx264"`,
		`"chroma":"4:4:4"`,
		`"bitrate_kbps":4000`,
		`"quality":"high"`,
		`"cdp_proxy_addr":"127.0.0.1:9222"`,
		`"profile_dir":"/home/user/.local/share/termcast-browser/profile"`,
	} {
		if !strings.Contains(wire, want) {
			t.Fatalf("session_status wire JSON %s missing %s", wire, want)
		}
	}
	gotStatus, err := UnmarshalControlMessage(rawStatus)
	if err != nil {
		t.Fatalf("UnmarshalControlMessage(session_status) error = %v", err)
	}
	if gotStatus.Type != MessageTypeSessionStatus || gotStatus.SessionStatus == nil || *gotStatus.SessionStatus != *statusMsg.SessionStatus {
		t.Fatalf("round-trip session_status = %+v, want %+v", gotStatus.SessionStatus, statusMsg.SessionStatus)
	}

	rawOnlyStatus := ControlMessage{
		Type: MessageTypeSessionStatus,
		SessionStatus: &SessionStatus{
			Codec:   "raw",
			Encoder: "raw",
			Quality: "balanced",
		},
	}
	rawOnlyBytes, err := rawOnlyStatus.Marshal()
	if err != nil {
		t.Fatalf("Marshal(raw session_status) error = %v", err)
	}
	if strings.Contains(string(rawOnlyBytes), `"bitrate_kbps"`) {
		t.Fatalf("expected zero bitrate_kbps to be omitted in %s", rawOnlyBytes)
	}
	if strings.Contains(string(rawOnlyBytes), `"chroma"`) {
		t.Fatalf("expected empty chroma to be omitted in %s", rawOnlyBytes)
	}

	settingsMsg := ControlMessage{
		Type:           MessageTypeStreamSettings,
		StreamSettings: &StreamSettings{Quality: "low"},
	}
	rawSettings, err := settingsMsg.Marshal()
	if err != nil {
		t.Fatalf("Marshal(stream_settings) error = %v", err)
	}
	if !strings.Contains(string(rawSettings), `"type":"stream_settings"`) || !strings.Contains(string(rawSettings), `"quality":"low"`) {
		t.Fatalf("unexpected stream_settings wire JSON: %s", rawSettings)
	}
	gotSettings, err := UnmarshalControlMessage(rawSettings)
	if err != nil {
		t.Fatalf("UnmarshalControlMessage(stream_settings) error = %v", err)
	}
	if gotSettings.Type != MessageTypeStreamSettings || gotSettings.StreamSettings == nil || gotSettings.StreamSettings.Quality != "low" {
		t.Fatalf("round-trip stream_settings = %+v, want quality=low", gotSettings)
	}

	// Older peer decoding a newer message ignores unknown fields cleanly under protocol.Version = 1.
	type legacyControlMessage struct {
		Type MessageType `json:"type"`
	}
	var legacy legacyControlMessage
	if err := json.Unmarshal(rawStatus, &legacy); err != nil {
		t.Fatalf("legacy unmarshal of session_status failed: %v", err)
	}
	if legacy.Type != MessageTypeSessionStatus {
		t.Fatalf("legacy.Type = %q, want %q", legacy.Type, MessageTypeSessionStatus)
	}
}

func TestNetworkFeedbackControlMessageRoundTripAndOmitZero(t *testing.T) {
	orig := ControlMessage{
		Type: MessageTypeNetworkFeedback,
		NetworkFeedback: &NetworkFeedback{
			EchoTimestampNs: 123456789,
			HoldTimeMs:      1.25,
			BytesReceived:   64000,
			FramesReceived:  5,
			WindowMs:        150.5,
			RecvDeltaMs:     148.0,
			SendDeltaMs:     140.0,
			RenderBacklog:   2,
			FramesDropped:   1,
		},
	}
	raw, err := orig.Marshal()
	if err != nil {
		t.Fatalf("Marshal(network_feedback) error = %v", err)
	}
	wire := string(raw)
	for _, want := range []string{
		`"type":"network_feedback"`,
		`"echo_timestamp_ns":123456789`,
		`"hold_time_ms":1.25`,
		`"bytes_received":64000`,
		`"frames_received":5`,
		`"window_ms":150.5`,
		`"recv_delta_ms":148`,
		`"send_delta_ms":140`,
		`"render_backlog":2`,
		`"frames_dropped":1`,
	} {
		if !strings.Contains(wire, want) {
			t.Fatalf("network_feedback wire JSON %s missing %s", wire, want)
		}
	}
	got, err := UnmarshalControlMessage(raw)
	if err != nil {
		t.Fatalf("UnmarshalControlMessage(network_feedback) error = %v", err)
	}
	if got.Type != MessageTypeNetworkFeedback || got.NetworkFeedback == nil || *got.NetworkFeedback != *orig.NetworkFeedback {
		t.Fatalf("round-trip network_feedback = %+v, want %+v", got.NetworkFeedback, orig.NetworkFeedback)
	}

	minimal := ControlMessage{
		Type:            MessageTypeNetworkFeedback,
		NetworkFeedback: &NetworkFeedback{EchoTimestampNs: 999},
	}
	minRaw, err := minimal.Marshal()
	if err != nil {
		t.Fatalf("Marshal(minimal network_feedback) error = %v", err)
	}
	minWire := string(minRaw)
	for _, omit := range []string{`"hold_time_ms"`, `"bytes_received"`, `"frames_received"`, `"render_backlog"`, `"frames_dropped"`} {
		if strings.Contains(minWire, omit) {
			t.Fatalf("expected zero field %s omitted from %s", omit, minWire)
		}
	}
}
