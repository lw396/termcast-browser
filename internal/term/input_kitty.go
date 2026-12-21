package term

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lw396/termcast-browser/internal/protocol"
)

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

type kittyKeyFields struct {
	cps          kittyCodepoints
	mods         protocol.Modifiers
	action       protocol.KeyAction
	explicitText string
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
	explicitText := ""
	if len(sections) >= 3 && sections[2] != "" {
		explicitText = decodeCodepointText(sections[2])
	}
	return classifyKittyKey(consumed, kittyKeyFields{
		cps:          cps,
		mods:         mods,
		action:       action,
		explicitText: explicitText,
	})
}

func classifyKittyKey(consumed int, f kittyKeyFields) parseResult {
	if isExitChord(f.cps, f.mods) {
		if f.action == protocol.KeyDown {
			return parseResult{consumed: consumed, exit: true}
		}
		return parseResult{consumed: consumed}
	}
	if sc := matchLocalShortcut(f.cps, f.mods); sc != ShortcutNone {
		if f.action == protocol.KeyDown {
			return shortcutResult(consumed, sc)
		}
		return parseResult{consumed: consumed}
	}
	return keyResult(consumed, buildKittyKeyEvent(f))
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
	if sc := matchZoomShortcut(cps, mods); sc != ShortcutNone {
		return sc
	}
	if mods&protocol.ModShift == 0 && (cps.key == ',' || cps.base == ',') {
		return ShortcutOpenSettings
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

func matchZoomShortcut(cps kittyCodepoints, mods protocol.Modifiers) ShortcutKind {
	const (
		kittyKP0        = 57399
		kittyKPSubtract = 57412
		kittyKPAdd      = 57413
	)
	if cps.key == '+' || cps.key == '=' || cps.shifted == '+' || cps.base == '=' || cps.key == kittyKPAdd {
		return ShortcutZoomIn
	}
	if mods&protocol.ModShift != 0 {
		return ShortcutNone
	}
	if cps.key == '-' || cps.base == '-' || cps.key == kittyKPSubtract {
		return ShortcutZoomOut
	}
	if cps.key == '0' || cps.base == '0' || cps.key == kittyKP0 {
		return ShortcutZoomReset
	}
	return ShortcutNone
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
	if final == '~' {
		if parts := strings.Split(body, ";"); len(parts) == 3 && parts[0] == "27" {
			if cp, err := strconv.Atoi(parts[2]); err == nil && cp > 0 {
				mods, action := parseKittyModifiersAndEvent(parts[1])
				return classifyKittyKey(consumed, kittyKeyFields{
					cps:    kittyCodepoints{key: cp},
					mods:   mods,
					action: action,
				})
			}
		}
	}

	first, rest, _ := strings.Cut(body, ";")
	mods := protocol.Modifiers(0)
	action := protocol.KeyDown
	if rest != "" {
		mods, action = parseKittyModifiersAndEvent(rest)
	}
	if final == 'Z' {
		return classifyKittyKey(consumed, kittyKeyFields{
			cps:    kittyCodepoints{key: 9},
			mods:   mods | protocol.ModShift,
			action: action,
		})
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
