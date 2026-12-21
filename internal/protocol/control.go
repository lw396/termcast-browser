package protocol

import (
	"cmp"
	json "encoding/json/v2"
	"slices"
)

type MessageType string

const (
	MessageTypeMouse            MessageType = "mouse"
	MessageTypeKey              MessageType = "key"
	MessageTypeResize           MessageType = "resize"
	MessageTypeNavigate         MessageType = "navigate"
	MessageTypeTab              MessageType = "tab"
	MessageTypeTakeover         MessageType = "takeover"
	MessageTypeWorkspaceState   MessageType = "workspace_state"
	MessageTypePaste            MessageType = "paste"
	MessageTypeClipboard        MessageType = "clipboard"
	MessageTypeZoom             MessageType = "zoom"
	MessageTypeRequestKeyFrame  MessageType = "request_keyframe"
	MessageTypeSessionPreempted MessageType = "session_preempted"
	MessageTypeSessionStatus    MessageType = "session_status"
	MessageTypeStreamSettings   MessageType = "stream_settings"
	MessageTypeNetworkFeedback  MessageType = "network_feedback"
)

type Modifiers uint8

const (
	ModAlt Modifiers = 1 << iota
	ModCtrl
	ModMeta
	ModShift
)

type MouseAction string

const (
	MouseMove  MouseAction = "move"
	MouseDown  MouseAction = "down"
	MouseUp    MouseAction = "up"
	MouseWheel MouseAction = "wheel"
)

type MouseButton string

const (
	MouseButtonNone   MouseButton = "none"
	MouseButtonLeft   MouseButton = "left"
	MouseButtonMiddle MouseButton = "middle"
	MouseButtonRight  MouseButton = "right"
)

type MouseEvent struct {
	Action    MouseAction `json:"action"`
	Button    MouseButton `json:"button,omitempty"`
	X         float64     `json:"x"`
	Y         float64     `json:"y"`
	DeltaX    float64     `json:"delta_x,omitzero"`
	DeltaY    float64     `json:"delta_y,omitzero"`
	Modifiers Modifiers   `json:"modifiers,omitzero"`
}

type KeyAction string

const (
	KeyDown   KeyAction = "down"
	KeyUp     KeyAction = "up"
	KeyRepeat KeyAction = "repeat"
)

type KeyEvent struct {
	Action    KeyAction `json:"action"`
	Key       string    `json:"key,omitempty"`
	Code      string    `json:"code,omitempty"`
	Text      string    `json:"text,omitempty"`
	Modifiers Modifiers `json:"modifiers,omitzero"`
}

type ResizeEvent = Viewport

type NavigateAction string

const (
	NavigateURL     NavigateAction = "url"
	NavigateBack    NavigateAction = "back"
	NavigateForward NavigateAction = "forward"
	NavigateReload  NavigateAction = "reload"
)

type NavigateEvent struct {
	Action NavigateAction `json:"action"`
	URL    string         `json:"url,omitempty"`
}

type TabAction string

const (
	TabNew    TabAction = "new"
	TabClose  TabAction = "close"
	TabSelect TabAction = "select"
)

type TabEvent struct {
	Action TabAction `json:"action"`
	PageID string    `json:"page_id,omitempty"`
	URL    string    `json:"url,omitempty"`
}

type TakeoverEvent struct {
	Space  string `json:"space"`
	Paused bool   `json:"paused"`
}

type PasteEvent struct {
	Text string `json:"text"`
}

type ClipboardEvent struct {
	Text string `json:"text"`
}

type ZoomAction string

const (
	ZoomIn    ZoomAction = "in"
	ZoomOut   ZoomAction = "out"
	ZoomReset ZoomAction = "reset"
)

type ZoomEvent struct {
	Action ZoomAction `json:"action"`
}

type KeyFrameRequest struct {
	Reason string `json:"reason,omitempty"`
}

type SessionStatus struct {
	Codec        string           `json:"codec,omitempty"`
	Encoder      string           `json:"encoder,omitempty"`
	Chroma       string           `json:"chroma,omitempty"`
	BitrateKbps  int              `json:"bitrate_kbps,omitzero"`
	Quality      string           `json:"quality,omitempty"`
	LinkState    string           `json:"link_state,omitempty"`
	AdaptiveTier string           `json:"adaptive_tier,omitempty"`
	CDPProxyAddr string           `json:"cdp_proxy_addr,omitempty"`
	ProfileDir   string           `json:"profile_dir,omitempty"`
	Pipeline     *PipelineMetrics `json:"pipeline,omitzero"`
}

type StreamSettings struct {
	Quality string `json:"quality,omitempty"`
}

type NetworkFeedback struct {
	EchoTimestampNs int64   `json:"echo_timestamp_ns,omitzero"`
	HoldTimeMs      float64 `json:"hold_time_ms,omitzero"`
	BytesReceived   uint64  `json:"bytes_received,omitzero"`
	FramesReceived  uint32  `json:"frames_received,omitzero"`
	WindowMs        float64 `json:"window_ms,omitzero"`
	RecvDeltaMs     float64 `json:"recv_delta_ms,omitzero"`
	SendDeltaMs     float64 `json:"send_delta_ms,omitzero"`
	RenderBacklog   int     `json:"render_backlog,omitzero"`
	FramesDropped   uint32  `json:"frames_dropped,omitzero"`
}

type WorkspaceKind string

const (
	WorkspaceUser  WorkspaceKind = "user"
	WorkspaceAgent WorkspaceKind = "agent"

	UserSpace         = "user"
	DefaultAgentSpace = "agent"
)

type PageSummary struct {
	PageID      string        `json:"page_id"`
	Space       string        `json:"space"`
	Kind        WorkspaceKind `json:"kind"`
	Title       string        `json:"title,omitempty"`
	URL         string        `json:"url,omitempty"`
	AgentPaused bool          `json:"agent_paused,omitzero"`
	Width       int           `json:"width,omitzero"`
	Height      int           `json:"height,omitzero"`
	Zoom        float64       `json:"zoom,omitzero"`
}

func (p PageSummary) EffectiveSpace() string {
	if p.Space != "" {
		return p.Space
	}
	if p.Kind == WorkspaceUser {
		return UserSpace
	}
	return DefaultAgentSpace
}

type WorkspaceState struct {
	FocusedPageID string        `json:"focused_page_id,omitempty"`
	Pages         []PageSummary `json:"pages,omitempty"`
}

func (s WorkspaceState) FocusedPage() (PageSummary, bool) {
	if s.FocusedPageID == "" {
		return PageSummary{}, false
	}
	idx := slices.IndexFunc(s.Pages, func(p PageSummary) bool {
		return p.PageID == s.FocusedPageID
	})
	if idx < 0 {
		return PageSummary{}, false
	}
	return s.Pages[idx], true
}

func (s WorkspaceState) AdjacentPageID(delta int) string {
	n := len(s.Pages)
	if n <= 1 {
		return ""
	}
	idx := slices.IndexFunc(s.Pages, func(p PageSummary) bool {
		return p.PageID == s.FocusedPageID
	})
	if idx < 0 {
		return s.Pages[0].PageID
	}
	next := (idx + delta) % n
	if next < 0 {
		next += n
	}
	return s.Pages[next].PageID
}

func (s WorkspaceState) IsSpacePaused(space string) bool {
	target := cmp.Or(space, DefaultAgentSpace)
	return slices.ContainsFunc(s.Pages, func(p PageSummary) bool {
		return p.Kind == WorkspaceAgent && p.EffectiveSpace() == target && p.AgentPaused
	})
}

func (s WorkspaceState) AgentPages() []PageSummary {
	var pages []PageSummary
	for _, p := range s.Pages {
		if p.Kind == WorkspaceAgent {
			pages = append(pages, p)
		}
	}
	return pages
}

type ControlMessage struct {
	Type            MessageType      `json:"type"`
	Mouse           *MouseEvent      `json:"mouse,omitzero"`
	Key             *KeyEvent        `json:"key,omitzero"`
	Resize          *ResizeEvent     `json:"resize,omitzero"`
	Navigate        *NavigateEvent   `json:"navigate,omitzero"`
	Tab             *TabEvent        `json:"tab,omitzero"`
	Takeover        *TakeoverEvent   `json:"takeover,omitzero"`
	WorkspaceState  *WorkspaceState  `json:"workspace_state,omitzero"`
	Paste           *PasteEvent      `json:"paste,omitzero"`
	Clipboard       *ClipboardEvent  `json:"clipboard,omitzero"`
	Zoom            *ZoomEvent       `json:"zoom,omitzero"`
	RequestKeyFrame *KeyFrameRequest `json:"request_keyframe,omitzero"`
	SessionStatus   *SessionStatus   `json:"session_status,omitzero"`
	StreamSettings  *StreamSettings  `json:"stream_settings,omitzero"`
	NetworkFeedback *NetworkFeedback `json:"network_feedback,omitzero"`
}

func (m ControlMessage) Marshal() ([]byte, error) {
	return json.Marshal(m)
}

func UnmarshalControlMessage(data []byte) (ControlMessage, error) {
	var msg ControlMessage
	err := json.Unmarshal(data, &msg)
	return msg, err
}
