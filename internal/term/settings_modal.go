package term

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/lw396/termcast-browser/internal/protocol"
)

const (
	modalMaxWidth        = 74
	modalTwoColMinInnerW = 54
	modalCloseLabel      = "[×]"
	modalEmptyValue      = "—"
)

type SettingsStatus struct {
	Transport      string
	Target         string
	Codec          string
	Encoder        string
	Chroma         string
	BitrateKbps    int
	LinkState      string
	AdaptiveTier   string
	CanvasWidth    int
	CanvasHeight   int
	ViewportWidth  int
	ViewportHeight int
	EffectiveDPR   float64
	GraphicsMode   GraphicsMode
	CDPProxyAddr   string
	ProfileDir     string
	Workspace      string
	Pipeline       PipelineDiagnostics
}

type SettingsItemKind uint8

const (
	SettingsItemStepper SettingsItemKind = iota
	SettingsItemToggle
	SettingsItemAction
)

type SettingsItem struct {
	ID       string
	Label    string
	Value    string
	Note     string
	Kind     SettingsItemKind
	Disabled bool
}

type SettingsActionKind uint8

const (
	SettingsActionNone SettingsActionKind = iota
	SettingsActionClose
	SettingsActionPrev
	SettingsActionNext
	SettingsActionActivate
	SettingsActionSelect
	SettingsActionReset
)

type SettingsAction struct {
	Kind   SettingsActionKind
	ItemID string
}

type modalRect struct {
	left   int
	top    int
	right  int
	bottom int
}

func (r modalRect) contains(col, row int) bool {
	return col >= r.left && col <= r.right && row >= r.top && row <= r.bottom
}

type modalHit struct {
	row      int
	startCol int
	endCol   int
	itemIdx  int
	action   SettingsAction
}

type SettingsModal struct {
	mu          sync.Mutex
	out         io.Writer
	theme       Theme
	ws          WinSize
	status      SettingsStatus
	items       []SettingsItem
	selected    int
	feedback    string
	feedbackErr bool
	bounds      modalRect
	hits        []modalHit
	layoutDirty bool
}

func NewSettingsModal(out io.Writer) *SettingsModal {
	return &SettingsModal{
		out:         out,
		theme:       DefaultTheme(),
		layoutDirty: true,
	}
}

func (m *SettingsModal) SetTheme(theme Theme) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.theme = theme
}

func (m *SettingsModal) SetWinSize(ws WinSize) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ws != ws {
		m.ws = ws
		m.layoutDirty = true
	}
}

func (m *SettingsModal) SetStatus(status SettingsStatus) {
	m.mu.Lock()
	defer m.mu.Unlock()
	status.Pipeline = clonePipelineDiagnostics(status.Pipeline)
	m.status = status
	m.layoutDirty = true
}

func (m *SettingsModal) SetItems(items []SettingsItem) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items = slices.Clone(items)
	if len(m.items) == 0 {
		m.selected = 0
	} else {
		m.selected = max(0, min(m.selected, len(m.items)-1))
	}
	m.layoutDirty = true
}

func (m *SettingsModal) SetFeedback(text string, isError bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.feedback = strings.TrimSpace(text)
	m.feedbackErr = isError
}

func (m *SettingsModal) ClearFeedback() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.feedback = ""
	m.feedbackErr = false
}

func (m *SettingsModal) HandleKey(evt protocol.KeyEvent) SettingsAction {
	if evt.Action == protocol.KeyUp {
		return SettingsAction{}
	}
	if evt.Key == "Escape" {
		return SettingsAction{Kind: SettingsActionClose}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.items) == 0 {
		return SettingsAction{}
	}
	return m.handleItemKeyLocked(evt)
}

func (m *SettingsModal) handleItemKeyLocked(evt protocol.KeyEvent) SettingsAction {
	switch evt.Key {
	case "ArrowUp", "k", "K":
		m.selected = (m.selected - 1 + len(m.items)) % len(m.items)
		return SettingsAction{Kind: SettingsActionSelect, ItemID: m.items[m.selected].ID}
	case "ArrowDown", "j", "J":
		m.selected = (m.selected + 1) % len(m.items)
		return SettingsAction{Kind: SettingsActionSelect, ItemID: m.items[m.selected].ID}
	}
	item := m.items[m.selected]
	if item.Disabled {
		return SettingsAction{}
	}
	switch evt.Key {
	case "ArrowLeft", "h", "H":
		if item.Kind == SettingsItemStepper || item.Kind == SettingsItemToggle {
			return SettingsAction{Kind: SettingsActionPrev, ItemID: item.ID}
		}
	case "ArrowRight", "l", "L":
		if item.Kind == SettingsItemStepper || item.Kind == SettingsItemToggle {
			return SettingsAction{Kind: SettingsActionNext, ItemID: item.ID}
		}
	case "Enter", " ":
		if item.Kind == SettingsItemStepper {
			return SettingsAction{Kind: SettingsActionNext, ItemID: item.ID}
		}
		return SettingsAction{Kind: SettingsActionActivate, ItemID: item.ID}
	case "0", "Backspace":
		if item.Kind == SettingsItemStepper || item.Kind == SettingsItemToggle {
			return SettingsAction{Kind: SettingsActionReset, ItemID: item.ID}
		}
	}
	return SettingsAction{}
}

func (m *SettingsModal) HandleMouse(evt MouseCellEvent) SettingsAction {
	if evt.Action != protocol.MouseDown || evt.Button != protocol.MouseButtonLeft {
		return SettingsAction{}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.layoutDirty {
		var discard bytes.Buffer
		m.renderLayoutLocked(&discard)
	}
	for _, h := range m.hits {
		if h.row == evt.Row && evt.Col >= h.startCol && evt.Col <= h.endCol {
			if h.itemIdx >= 0 && h.itemIdx < len(m.items) {
				m.selected = h.itemIdx
			}
			return h.action
		}
	}
	if !m.bounds.contains(evt.Col, evt.Row) {
		return SettingsAction{Kind: SettingsActionClose}
	}
	return SettingsAction{}
}

func (m *SettingsModal) Render() error {
	if m.out == nil {
		return errors.New("term: settings modal output is nil")
	}

	m.mu.Lock()
	var buf bytes.Buffer
	buf.WriteString(syncOutputBegin)
	buf.WriteString(hideCursor)
	m.renderLayoutLocked(&buf)
	buf.WriteString(syncOutputEnd)
	out := m.out
	m.mu.Unlock()

	_, err := out.Write(buf.Bytes())
	return err
}

func ClearCanvas(out io.Writer, theme Theme, ws WinSize) error {
	if out == nil {
		return errors.New("term: canvas output is nil")
	}
	if ws.Cols <= 0 || ws.Rows <= TopBarRows {
		return nil
	}
	var buf bytes.Buffer
	buf.WriteString(syncOutputBegin)
	blank := strings.Repeat(" ", ws.Cols)
	bg := theme.BarStyle(theme.FG)
	for row := TopBarRows + 1; row <= ws.Rows; row++ {
		fmt.Fprintf(&buf, "\x1b[%d;1H%s%s%s", row, bg, blank, ansiReset)
	}
	buf.WriteString(syncOutputEnd)
	_, err := out.Write(buf.Bytes())
	return err
}

func (m *SettingsModal) addHitLocked(h modalHit) {
	if h.endCol < h.startCol {
		return
	}
	m.hits = append(m.hits, h)
}

func computeModalCardWidth(availCols int) int {
	if availCols <= 6 {
		return availCols
	}
	if availCols < 28 {
		return availCols - 2
	}
	return min(modalMaxWidth, availCols-4)
}

func formatItemControlBase(item SettingsItem) string {
	val := cmp.Or(item.Value, modalEmptyValue)
	switch item.Kind {
	case SettingsItemStepper:
		if item.Disabled {
			return val
		}
		return "‹ " + val + " ›"
	case SettingsItemToggle:
		return "[ " + val + " ]"
	default:
		return val
	}
}

func formatItemControl(item SettingsItem) string {
	base := formatItemControlBase(item)
	if item.Note != "" {
		return base + " (" + item.Note + ")"
	}
	return base
}

func formatTransportTarget(s SettingsStatus) string {
	tr := cmp.Or(s.Transport, modalEmptyValue)
	if s.Target == "" {
		return tr
	}
	return tr + " (" + s.Target + ")"
}

func formatCodecEncoder(s SettingsStatus) string {
	codec := cmp.Or(s.Codec, modalEmptyValue)
	if s.Chroma != "" {
		codec += " " + s.Chroma
	}
	if s.Encoder == "" || s.Encoder == s.Codec {
		return codec
	}
	return codec + " (" + s.Encoder + ")"
}

func formatBitrate(s SettingsStatus) string {
	if s.BitrateKbps > 0 {
		base := fmt.Sprintf("%d kbps", s.BitrateKbps)
		if s.AdaptiveTier != "" {
			return base + " (" + s.AdaptiveTier + ")"
		}
		return base
	}
	if s.Codec == "raw" {
		return "uncompressed"
	}
	return modalEmptyValue
}

func formatDimensions(w, h int, suffix string) string {
	if w <= 0 || h <= 0 {
		return modalEmptyValue
	}
	return fmt.Sprintf("%d×%d%s", w, h, suffix)
}

func formatViewportDPR(s SettingsStatus) string {
	vp := formatDimensions(s.ViewportWidth, s.ViewportHeight, "")
	if s.EffectiveDPR <= 0 {
		return vp
	}
	dpr := strconv.FormatFloat(s.EffectiveDPR, 'f', -1, 64) + "x"
	if vp == modalEmptyValue {
		return dpr
	}
	return vp + " (" + dpr + ")"
}

func writeFixedWidth(buf *bytes.Buffer, text string, width int) {
	buf.WriteString(text)
	if pad := width - displayWidth(text); pad > 0 {
		buf.WriteString(strings.Repeat(" ", pad))
	}
}
