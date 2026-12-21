package term

import (
	"bytes"
	"errors"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/lw396/termcast-browser/internal/protocol"
)

const (
	wheelScrollDelta = 120
	pasteEndSeq      = "\x1b[201~"
	maxStringSeqLen  = 4096
)

var ErrExitRequested = errors.New("term: exit requested")

type InputEventKind uint8

const (
	InputEventControl InputEventKind = iota
	InputEventTopBarMouse
	InputEventShortcut
	InputEventPaste
)

type ShortcutKind uint8

const (
	ShortcutNone ShortcutKind = iota
	ShortcutFocusAddressBar
	ShortcutNewTab
	ShortcutCloseTab
	ShortcutNextTab
	ShortcutPrevTab
	ShortcutTogglePause
	ShortcutZoomIn
	ShortcutZoomOut
	ShortcutZoomReset
	ShortcutOpenSettings
)

type MouseCellEvent struct {
	Col    int
	Row    int
	Action protocol.MouseAction
	Button protocol.MouseButton
}

type InputEvent struct {
	Kind     InputEventKind
	Control  *protocol.ControlMessage
	Mouse    *MouseCellEvent
	Shortcut ShortcutKind
	Paste    string
}

type InputParser struct {
	mu              sync.Mutex
	buf             []byte
	winSize         WinSize
	topBarRows      int
	canvasTransform CanvasTransform
	modalMode       bool
	inPaste         bool
	pasteBuf        bytes.Buffer
}

type parseResult struct {
	consumed int
	event    *InputEvent
	needMore bool
	exit     bool
}

func NewInputParser() *InputParser {
	return &InputParser{}
}

func (p *InputParser) SetWinSize(ws WinSize) {
	p.mu.Lock()
	p.winSize = ws
	p.mu.Unlock()
}

func (p *InputParser) SetTopBarRows(rows int) {
	p.mu.Lock()
	p.topBarRows = max(0, rows)
	p.mu.Unlock()
}

func (p *InputParser) SetCanvasTransform(tr CanvasTransform) {
	p.mu.Lock()
	p.canvasTransform = tr
	p.mu.Unlock()
}

func (p *InputParser) SetModalMode(active bool) {
	p.mu.Lock()
	p.modalMode = active
	p.mu.Unlock()
}

func (p *InputParser) Reset() {
	p.mu.Lock()
	p.buf = nil
	p.inPaste = false
	p.pasteBuf.Reset()
	p.mu.Unlock()
}

func CoalesceInputEvents(events []InputEvent) []InputEvent {
	if len(events) <= 1 {
		return events
	}
	out := make([]InputEvent, 0, len(events))
	for _, ev := range events {
		if len(out) > 0 && mergeMouseInputEvent(&out[len(out)-1], ev) {
			continue
		}
		out = append(out, ev)
	}
	return out
}

func mergeMouseInputEvent(prev *InputEvent, next InputEvent) bool {
	if prev.Kind != InputEventControl || next.Kind != InputEventControl {
		return false
	}
	if prev.Control == nil || next.Control == nil || prev.Control.Type != protocol.MessageTypeMouse || next.Control.Type != protocol.MessageTypeMouse {
		return false
	}
	pm, nm := prev.Control.Mouse, next.Control.Mouse
	if pm == nil || nm == nil || pm.Action != nm.Action || pm.Modifiers != nm.Modifiers {
		return false
	}
	switch pm.Action {
	case protocol.MouseMove:
		if pm.Button != nm.Button {
			return false
		}
		cloned := *nm
		prev.Control = &protocol.ControlMessage{Type: protocol.MessageTypeMouse, Mouse: &cloned}
		prev.Mouse = next.Mouse
		return true
	case protocol.MouseWheel:
		merged := *pm
		merged.X, merged.Y = nm.X, nm.Y
		merged.DeltaX += nm.DeltaX
		merged.DeltaY += nm.DeltaY
		prev.Control = &protocol.ControlMessage{Type: protocol.MessageTypeMouse, Mouse: &merged}
		prev.Mouse = next.Mouse
		return true
	default:
		return false
	}
}

func (p *InputParser) FeedEvents(data []byte) ([]InputEvent, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.buf = append(p.buf, data...)
	var events []InputEvent

	for len(p.buf) > 0 {
		var res parseResult
		if p.inPaste {
			res = p.consumePaste(p.buf)
		} else {
			res = p.parseNext(p.buf)
		}
		if res.needMore {
			break
		}
		p.buf = p.buf[res.consumed:]
		if res.exit {
			return events, ErrExitRequested
		}
		if res.event != nil {
			events = append(events, *res.event)
		}
	}

	if len(p.buf) == 0 {
		p.buf = p.buf[:0]
	} else {
		p.buf = bytes.Clone(p.buf)
	}
	return events, nil
}

func (p *InputParser) consumePaste(buf []byte) parseResult {
	end := []byte(pasteEndSeq)
	idx := bytes.Index(buf, end)
	if idx >= 0 {
		p.pasteBuf.Write(buf[:idx])
		text := p.pasteBuf.String()
		p.pasteBuf.Reset()
		p.inPaste = false
		return parseResult{
			consumed: idx + len(end),
			event:    &InputEvent{Kind: InputEventPaste, Paste: text},
		}
	}

	safe := safePastePrefixLen(buf, end)
	if safe > 0 {
		p.pasteBuf.Write(buf[:safe])
		return parseResult{consumed: safe}
	}
	return parseResult{needMore: true}
}

func safePastePrefixLen(buf, marker []byte) int {
	maxTail := min(len(buf), len(marker)-1)
	for tail := maxTail; tail > 0; tail-- {
		if bytes.HasPrefix(marker, buf[len(buf)-tail:]) {
			return len(buf) - tail
		}
	}
	return len(buf)
}

func (p *InputParser) parseNext(buf []byte) parseResult {
	b := buf[0]
	if b == 0x1b {
		return p.parseEscape(buf)
	}
	if b == 0x1c || b == 0x11 {
		return parseResult{consumed: 1, exit: true}
	}
	if b < 0x20 || b == 0x7f {
		return parseLegacyControl(b)
	}
	return parseUTF8Rune(buf)
}

func (p *InputParser) parseEscape(buf []byte) parseResult {
	if len(buf) == 1 {
		return keyResult(1, protocol.KeyEvent{Action: protocol.KeyDown, Key: "Escape", Code: "Escape"})
	}

	switch buf[1] {
	case '[':
		return p.parseCSI(buf)
	case 'O':
		return parseSS3(buf)
	case '_', ']', 'P':
		return consumeStringSequence(buf)
	case 0x1b:
		return keyResult(1, protocol.KeyEvent{Action: protocol.KeyDown, Key: "Escape", Code: "Escape"})
	}

	if buf[1] >= 0x20 && buf[1] < 0x7f {
		r := rune(buf[1])
		return keyResult(2, protocol.KeyEvent{
			Action:    protocol.KeyDown,
			Key:       string(r),
			Code:      codeForRune(r),
			Modifiers: protocol.ModAlt,
		})
	}
	return keyResult(1, protocol.KeyEvent{Action: protocol.KeyDown, Key: "Escape", Code: "Escape"})
}

func (p *InputParser) parseCSI(buf []byte) parseResult {
	end := findCSIFinalByte(buf[2:])
	if end < 0 {
		return parseResult{needMore: true}
	}
	consumed := 2 + end + 1
	body := string(buf[2 : 2+end])
	final := buf[2+end]

	if strings.HasPrefix(body, "<") && (final == 'M' || final == 'm') {
		return p.parseSGRMouse(consumed, body[1:], final)
	}
	if final == '~' && body == "200" {
		p.inPaste = true
		p.pasteBuf.Reset()
		return parseResult{consumed: consumed}
	}
	if final == 'u' {
		return parseKittyKey(consumed, body)
	}
	if strings.HasPrefix(body, "?") || final == 'I' || final == 'O' || final == 'c' {
		return parseResult{consumed: consumed}
	}
	return parseFunctionalCSI(consumed, body, final)
}

func (p *InputParser) parseSGRMouse(consumed int, body string, final byte) parseResult {
	parts := strings.Split(body, ";")
	if len(parts) != 3 {
		return parseResult{consumed: consumed}
	}
	pb, err1 := strconv.Atoi(parts[0])
	px, err2 := strconv.Atoi(parts[1])
	py, err3 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return parseResult{consumed: consumed}
	}

	if p.topBarRows > 0 && py <= p.topBarRows {
		raw := buildMouseEvent(sgrMouseInput{pb: pb, final: final, x: float64(px), y: float64(py)})
		return parseResult{
			consumed: consumed,
			event: &InputEvent{
				Kind: InputEventTopBarMouse,
				Mouse: &MouseCellEvent{
					Col:    px,
					Row:    py,
					Action: raw.Action,
					Button: raw.Button,
				},
			},
		}
	}

	x, y := p.cellToCoords(px, py)
	evt := buildMouseEvent(sgrMouseInput{pb: pb, final: final, x: x, y: y})
	cell := &MouseCellEvent{Col: px, Row: py, Action: evt.Action, Button: evt.Button}
	if p.canvasTransform.Active() {
		pt := p.canvasTransform.CanvasToPage(evt.X, evt.Y)
		if !pt.Inside && (evt.Action == protocol.MouseDown || evt.Action == protocol.MouseWheel) {
			if p.modalMode {
				return parseResult{consumed: consumed, event: &InputEvent{Kind: InputEventControl, Mouse: cell}}
			}
			return parseResult{consumed: consumed}
		}
		evt.X = pt.X
		evt.Y = pt.Y
	}
	return parseResult{
		consumed: consumed,
		event: &InputEvent{
			Kind:    InputEventControl,
			Control: &protocol.ControlMessage{Type: protocol.MessageTypeMouse, Mouse: &evt},
			Mouse:   cell,
		},
	}
}

type sgrMouseInput struct {
	pb    int
	final byte
	x     float64
	y     float64
}

func (p *InputParser) cellToCoords(col, row int) (float64, float64) {
	ws := p.winSize
	canvasRow := max(1, row-p.topBarRows)
	if ws.Cols <= 0 || ws.Rows <= 0 {
		return float64(col), float64(canvasRow)
	}
	cellW, cellH := ws.CellSizePx()
	x := (float64(max(col-1, 0)) + 0.5) * cellW
	y := (float64(max(canvasRow-1, 0)) + 0.5) * cellH
	return x, y
}

func buildMouseEvent(in sgrMouseInput) protocol.MouseEvent {
	evt := protocol.MouseEvent{
		X:         in.x,
		Y:         in.y,
		Modifiers: sgrModifiers(in.pb),
	}
	btnCode := in.pb & 3
	if in.pb&64 != 0 {
		evt.Action = protocol.MouseWheel
		evt.Button = protocol.MouseButtonNone
		applyWheelDelta(&evt, btnCode)
		return evt
	}
	evt.Button = sgrButton(btnCode)
	if in.pb&32 != 0 {
		evt.Action = protocol.MouseMove
		return evt
	}
	if in.final == 'm' {
		evt.Action = protocol.MouseUp
		return evt
	}
	evt.Action = protocol.MouseDown
	return evt
}

func applyWheelDelta(evt *protocol.MouseEvent, btnCode int) {
	switch btnCode {
	case 0:
		evt.DeltaY = -wheelScrollDelta
	case 1:
		evt.DeltaY = wheelScrollDelta
	case 2:
		evt.DeltaX = -wheelScrollDelta
	case 3:
		evt.DeltaX = wheelScrollDelta
	}
}

func sgrModifiers(pb int) protocol.Modifiers {
	var mods protocol.Modifiers
	if pb&4 != 0 {
		mods |= protocol.ModShift
	}
	if pb&8 != 0 {
		mods |= protocol.ModAlt
	}
	if pb&16 != 0 {
		mods |= protocol.ModCtrl
	}
	return mods
}

func sgrButton(code int) protocol.MouseButton {
	switch code {
	case 0:
		return protocol.MouseButtonLeft
	case 1:
		return protocol.MouseButtonMiddle
	case 2:
		return protocol.MouseButtonRight
	default:
		return protocol.MouseButtonNone
	}
}

func parseSS3(buf []byte) parseResult {
	if len(buf) < 3 {
		return parseResult{needMore: true}
	}
	keyName := letterCSIKey(buf[2])
	if keyName == "" {
		return parseResult{consumed: 3}
	}
	return keyResult(3, protocol.KeyEvent{Action: protocol.KeyDown, Key: keyName, Code: keyName})
}

func consumeStringSequence(buf []byte) parseResult {
	for i := 2; i < len(buf); i++ {
		if buf[1] == ']' && buf[i] == 0x07 {
			return parseResult{consumed: i + 1}
		}
		if buf[i] == 0x1b && i+1 < len(buf) && buf[i+1] == '\\' {
			return parseResult{consumed: i + 2}
		}
	}
	if len(buf) >= maxStringSeqLen {
		return parseResult{consumed: len(buf)}
	}
	return parseResult{needMore: true}
}

func findCSIFinalByte(rest []byte) int {
	for i, b := range rest {
		if b >= 0x40 && b <= 0x7e {
			return i
		}
	}
	return -1
}

func parseLegacyControl(b byte) parseResult {
	switch b {
	case '\r', '\n':
		return keyResult(1, protocol.KeyEvent{Action: protocol.KeyDown, Key: "Enter", Code: "Enter", Text: "\r"})
	case '\t':
		return keyResult(1, protocol.KeyEvent{Action: protocol.KeyDown, Key: "Tab", Code: "Tab"})
	case 0x08, 0x7f:
		return keyResult(1, protocol.KeyEvent{Action: protocol.KeyDown, Key: "Backspace", Code: "Backspace"})
	}
	if b >= 0x01 && b <= 0x1a {
		ch := rune('a' + b - 1)
		return keyResult(1, protocol.KeyEvent{
			Action:    protocol.KeyDown,
			Key:       string(ch),
			Code:      codeForRune(ch),
			Modifiers: protocol.ModCtrl,
		})
	}
	return parseResult{consumed: 1}
}

func parseUTF8Rune(buf []byte) parseResult {
	if !utf8.FullRune(buf) {
		return parseResult{needMore: true}
	}
	r, size := utf8.DecodeRune(buf)
	if r == utf8.RuneError && size == 1 {
		return parseResult{consumed: 1}
	}
	s := string(r)
	return keyResult(size, protocol.KeyEvent{
		Action: protocol.KeyDown,
		Key:    s,
		Code:   codeForRune(r),
		Text:   s,
	})
}

func keyResult(consumed int, evt protocol.KeyEvent) parseResult {
	return parseResult{
		consumed: consumed,
		event: &InputEvent{
			Kind:    InputEventControl,
			Control: &protocol.ControlMessage{Type: protocol.MessageTypeKey, Key: &evt},
		},
	}
}

func shortcutResult(consumed int, sc ShortcutKind) parseResult {
	return parseResult{
		consumed: consumed,
		event:    &InputEvent{Kind: InputEventShortcut, Shortcut: sc},
	}
}
