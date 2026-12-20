package term

import (
	"bytes"
	"errors"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/lw396/termcast-browser/internal/protocol"
)

const (
	DefaultCellWidthPx  = 10
	DefaultCellHeightPx = 20

	wheelScrollDelta = 120
	pasteEndSeq      = "\x1b[201~"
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
)

type MouseCellEvent struct {
	Col       int
	Row       int
	Action    protocol.MouseAction
	Button    protocol.MouseButton
	DeltaX    float64
	DeltaY    float64
	Modifiers protocol.Modifiers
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

func (p *InputParser) Feed(data []byte) ([]protocol.ControlMessage, error) {
	events, err := p.FeedEvents(data)
	var msgs []protocol.ControlMessage
	for _, ev := range events {
		if ev.Control != nil {
			msgs = append(msgs, *ev.Control)
		}
	}
	return msgs, err
}

func (p *InputParser) FeedEvents(data []byte) ([]InputEvent, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.buf = append(p.buf, data...)
	var events []InputEvent

	for len(p.buf) > 0 {
		res := p.parseStep()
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

func (p *InputParser) parseStep() parseResult {
	if p.inPaste {
		return p.consumePaste(p.buf)
	}
	return p.parseNext(p.buf)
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
					Col:       px,
					Row:       py,
					Action:    raw.Action,
					Button:    raw.Button,
					DeltaX:    raw.DeltaX,
					DeltaY:    raw.DeltaY,
					Modifiers: raw.Modifiers,
				},
			},
		}
	}

	x, y := p.cellToCoords(px, py)
	evt := buildMouseEvent(sgrMouseInput{pb: pb, final: final, x: x, y: y})
	if p.canvasTransform.Active() {
		pt := p.canvasTransform.CanvasToPage(evt.X, evt.Y)
		if !pt.Inside && (evt.Action == protocol.MouseDown || evt.Action == protocol.MouseWheel) {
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
	cellW := float64(DefaultCellWidthPx)
	cellH := float64(DefaultCellHeightPx)
	if ws.WidthPx > 0 && ws.HeightPx > 0 {
		cellW = float64(ws.WidthPx) / float64(ws.Cols)
		cellH = float64(ws.HeightPx) / float64(ws.Rows)
	}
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

type kittyCodepoints struct {
	key     int
	shifted int
	base    int
}

type kittyKeySpec struct {
	key         string
	code        string
	defaultText string
}

func parseKittyKey(consumed int, body string) parseResult {
	sections := strings.Split(body, ";")
	cps := parseKittyKeyCodepoints(sections[0])
	if cps.key == 0 {
		return parseResult{consumed: consumed}
	}

	var mods protocol.Modifiers
	action := protocol.KeyDown
	if len(sections) >= 2 && sections[1] != "" {
		mods, action = parseKittyModifiersAndEvent(sections[1])
	}
	if isExitChord(cps, mods) {
		if action == protocol.KeyDown {
			return parseResult{consumed: consumed, exit: true}
		}
		return parseResult{consumed: consumed}
	}
	if sc := matchLocalShortcut(cps, mods); sc != ShortcutNone {
		if action == protocol.KeyDown {
			return shortcutResult(consumed, sc)
		}
		return parseResult{consumed: consumed}
	}

	explicitText := ""
	if len(sections) >= 3 && sections[2] != "" {
		explicitText = decodeCodepointText(sections[2])
	}
	evt := buildKittyKeyEvent(kittyKeyFields{
		cps:          cps,
		mods:         mods,
		action:       action,
		explicitText: explicitText,
	})
	return keyResult(consumed, evt)
}

type kittyKeyFields struct {
	cps          kittyCodepoints
	mods         protocol.Modifiers
	action       protocol.KeyAction
	explicitText string
}

func buildKittyKeyEvent(f kittyKeyFields) protocol.KeyEvent {
	codeCP := f.cps.key
	if f.cps.base > 0 {
		codeCP = f.cps.base
	}
	spec := specialKittyKey(f.cps.key)
	if spec.key == "" {
		displayCP := selectKittyDisplayCP(f)
		spec.key = string(rune(displayCP))
		spec.code = codeForRune(rune(codeCP))
		if f.mods&(protocol.ModCtrl|protocol.ModAlt|protocol.ModMeta) == 0 && unicode.IsPrint(rune(displayCP)) {
			spec.defaultText = spec.key
		}
	}

	text := ""
	if f.action != protocol.KeyUp {
		text = f.explicitText
		if text == "" {
			text = spec.defaultText
		}
	}
	return protocol.KeyEvent{
		Action:    f.action,
		Key:       spec.key,
		Code:      spec.code,
		Text:      text,
		Modifiers: f.mods,
	}
}

func selectKittyDisplayCP(f kittyKeyFields) int {
	if f.cps.shifted > 0 && f.mods&protocol.ModShift != 0 {
		return f.cps.shifted
	}
	if f.explicitText != "" {
		if r, size := utf8.DecodeRuneInString(f.explicitText); size == len(f.explicitText) && unicode.IsPrint(r) {
			return int(r)
		}
	}
	if f.mods&protocol.ModShift != 0 && f.cps.key >= 'a' && f.cps.key <= 'z' {
		return f.cps.key - 'a' + 'A'
	}
	return f.cps.key
}

func parseKittyKeyCodepoints(section string) kittyCodepoints {
	parts := strings.Split(section, ":")
	var vals [3]int
	for i := range min(len(parts), 3) {
		if parts[i] == "" {
			continue
		}
		n, err := strconv.Atoi(parts[i])
		if err == nil && n > 0 {
			vals[i] = n
		}
	}
	return kittyCodepoints{key: vals[0], shifted: vals[1], base: vals[2]}
}

func parseKittyModifiersAndEvent(section string) (protocol.Modifiers, protocol.KeyAction) {
	modStr, evStr, _ := strings.Cut(section, ":")
	modNum := 1
	if modStr != "" {
		if n, err := strconv.Atoi(modStr); err == nil && n >= 1 {
			modNum = n
		}
	}
	action := protocol.KeyDown
	switch evStr {
	case "2":
		action = protocol.KeyRepeat
	case "3":
		action = protocol.KeyUp
	}
	return kittyModifiers(modNum - 1), action
}

func kittyModifiers(raw int) protocol.Modifiers {
	var mods protocol.Modifiers
	if raw&1 != 0 {
		mods |= protocol.ModShift
	}
	if raw&2 != 0 {
		mods |= protocol.ModAlt
	}
	if raw&4 != 0 {
		mods |= protocol.ModCtrl
	}
	if raw&8 != 0 {
		mods |= protocol.ModMeta
	}
	return mods
}

func isExitChord(cps kittyCodepoints, mods protocol.Modifiers) bool {
	if mods&protocol.ModCtrl == 0 || mods&(protocol.ModAlt|protocol.ModMeta) != 0 {
		return false
	}
	if cps.key == '\\' || cps.base == '\\' {
		return true
	}
	if mods&protocol.ModShift != 0 {
		return false
	}
	return lowerASCIICodepoint(cps.key) == 'q' || lowerASCIICodepoint(cps.base) == 'q'
}

func matchLocalShortcut(cps kittyCodepoints, mods protocol.Modifiers) ShortcutKind {
	if mods&protocol.ModCtrl == 0 || mods&(protocol.ModAlt|protocol.ModMeta) != 0 {
		return ShortcutNone
	}
	if cps.key == 9 || cps.base == 9 {
		if mods&protocol.ModShift != 0 {
			return ShortcutPrevTab
		}
		return ShortcutNextTab
	}
	if mods&protocol.ModShift == 0 {
		return ShortcutNone
	}
	ch := lowerASCIICodepoint(cps.key)
	if ch == 0 {
		ch = lowerASCIICodepoint(cps.base)
	}
	switch ch {
	case 'l':
		return ShortcutFocusAddressBar
	case 't':
		return ShortcutNewTab
	case 'w':
		return ShortcutCloseTab
	case 'p':
		return ShortcutTogglePause
	default:
		return ShortcutNone
	}
}

func lowerASCIICodepoint(cp int) rune {
	if cp >= 'A' && cp <= 'Z' {
		return rune(cp - 'A' + 'a')
	}
	if cp >= 'a' && cp <= 'z' {
		return rune(cp)
	}
	return 0
}

func decodeCodepointText(section string) string {
	var b strings.Builder
	for part := range strings.SplitSeq(section, ":") {
		cp, err := strconv.Atoi(part)
		if err != nil || cp <= 0 || !utf8.ValidRune(rune(cp)) {
			continue
		}
		b.WriteRune(rune(cp))
	}
	return b.String()
}

func parseFunctionalCSI(consumed int, body string, final byte) parseResult {
	if isFunctionalExit(body, final) {
		return parseResult{consumed: consumed, exit: true}
	}
	if sc, ok := matchFunctionalShortcut(body, final); ok {
		return shortcutResult(consumed, sc)
	}

	first, rest, _ := strings.Cut(body, ";")
	mods := protocol.Modifiers(0)
	action := protocol.KeyDown
	if rest != "" {
		mods, action = parseKittyModifiersAndEvent(rest)
	}

	keyName := functionalCSIKey(first, final)
	if keyName == "" {
		return parseResult{consumed: consumed}
	}
	return keyResult(consumed, protocol.KeyEvent{
		Action:    action,
		Key:       keyName,
		Code:      keyName,
		Modifiers: mods,
	})
}

func isFunctionalExit(body string, final byte) bool {
	if final != '~' {
		return false
	}
	parts := strings.Split(body, ";")
	if len(parts) != 3 || parts[0] != "27" {
		return false
	}
	mods, _ := parseKittyModifiersAndEvent(parts[1])
	if mods&protocol.ModCtrl == 0 || mods&(protocol.ModAlt|protocol.ModMeta) != 0 {
		return false
	}
	if parts[2] == "92" {
		return true
	}
	return mods&protocol.ModShift == 0 && (parts[2] == "113" || parts[2] == "81")
}

func matchFunctionalShortcut(body string, final byte) (ShortcutKind, bool) {
	if final == 'Z' {
		_, rest, ok := strings.Cut(body, ";")
		if ok {
			mods, _ := parseKittyModifiersAndEvent(rest)
			if mods&protocol.ModCtrl != 0 && mods&(protocol.ModAlt|protocol.ModMeta) == 0 {
				return ShortcutPrevTab, true
			}
		}
		return ShortcutNone, false
	}
	if final != '~' {
		return ShortcutNone, false
	}
	parts := strings.Split(body, ";")
	if len(parts) != 3 || parts[0] != "27" || parts[2] != "9" {
		return ShortcutNone, false
	}
	mods, _ := parseKittyModifiersAndEvent(parts[1])
	if mods&protocol.ModCtrl == 0 || mods&(protocol.ModAlt|protocol.ModMeta) != 0 {
		return ShortcutNone, false
	}
	if mods&protocol.ModShift != 0 {
		return ShortcutPrevTab, true
	}
	return ShortcutNextTab, true
}

func functionalCSIKey(param string, final byte) string {
	if final == '~' {
		switch param {
		case "2":
			return "Insert"
		case "3":
			return "Delete"
		case "5":
			return "PageUp"
		case "6":
			return "PageDown"
		case "7":
			return "Home"
		case "8":
			return "End"
		case "11":
			return "F1"
		case "12":
			return "F2"
		case "13":
			return "F3"
		case "14":
			return "F4"
		case "15":
			return "F5"
		case "17":
			return "F6"
		case "18":
			return "F7"
		case "19":
			return "F8"
		case "20":
			return "F9"
		case "21":
			return "F10"
		case "23":
			return "F11"
		case "24":
			return "F12"
		}
		return ""
	}
	return letterCSIKey(final)
}

func letterCSIKey(final byte) string {
	switch final {
	case 'A':
		return "ArrowUp"
	case 'B':
		return "ArrowDown"
	case 'C':
		return "ArrowRight"
	case 'D':
		return "ArrowLeft"
	case 'H':
		return "Home"
	case 'F':
		return "End"
	case 'P':
		return "F1"
	case 'Q':
		return "F2"
	case 'R':
		return "F3"
	case 'S':
		return "F4"
	default:
		return ""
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

func specialKittyKey(cp int) kittyKeySpec {
	switch cp {
	case 9:
		return kittyKeySpec{key: "Tab", code: "Tab"}
	case 13:
		return kittyKeySpec{key: "Enter", code: "Enter", defaultText: "\r"}
	case 27:
		return kittyKeySpec{key: "Escape", code: "Escape"}
	case 127:
		return kittyKeySpec{key: "Backspace", code: "Backspace"}
	case 57358:
		return kittyKeySpec{key: "CapsLock", code: "CapsLock"}
	case 57441:
		return kittyKeySpec{key: "Shift", code: "ShiftLeft"}
	case 57442:
		return kittyKeySpec{key: "Control", code: "ControlLeft"}
	case 57443:
		return kittyKeySpec{key: "Alt", code: "AltLeft"}
	case 57444:
		return kittyKeySpec{key: "Meta", code: "MetaLeft"}
	case 57447:
		return kittyKeySpec{key: "Shift", code: "ShiftRight"}
	case 57448:
		return kittyKeySpec{key: "Control", code: "ControlRight"}
	case 57449:
		return kittyKeySpec{key: "Alt", code: "AltRight"}
	case 57450:
		return kittyKeySpec{key: "Meta", code: "MetaRight"}
	default:
		return kittyKeySpec{}
	}
}

func codeForRune(r rune) string {
	switch {
	case r >= 'a' && r <= 'z':
		return "Key" + string(r-'a'+'A')
	case r >= 'A' && r <= 'Z':
		return "Key" + string(r)
	case r >= '0' && r <= '9':
		return "Digit" + string(r)
	case r == ' ':
		return "Space"
	case r == '-':
		return "Minus"
	case r == '=':
		return "Equal"
	case r == '[':
		return "BracketLeft"
	case r == ']':
		return "BracketRight"
	case r == '\\':
		return "Backslash"
	case r == ';':
		return "Semicolon"
	case r == '\'':
		return "Quote"
	case r == ',':
		return "Comma"
	case r == '.':
		return "Period"
	case r == '/':
		return "Slash"
	case r == '`':
		return "Backquote"
	default:
		return ""
	}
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
