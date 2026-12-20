package term_test

import (
	"errors"
	"testing"

	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/term"
)

var kittyKeyCases = []struct {
	name string
	raw  string
	want protocol.KeyEvent
}{
	{name: "plain key down", raw: "\x1b[97u", want: protocol.KeyEvent{Action: protocol.KeyDown, Key: "a", Code: "KeyA", Text: "a"}},
	{name: "key repeat", raw: "\x1b[97;1:2u", want: protocol.KeyEvent{Action: protocol.KeyRepeat, Key: "a", Code: "KeyA", Text: "a"}},
	{name: "key release", raw: "\x1b[97;1:3u", want: protocol.KeyEvent{Action: protocol.KeyUp, Key: "a", Code: "KeyA"}},
	{name: "shifted alternate key", raw: "\x1b[97:65;2u", want: protocol.KeyEvent{Action: protocol.KeyDown, Key: "A", Code: "KeyA", Text: "A", Modifiers: protocol.ModShift}},
	{name: "explicit text codepoints", raw: "\x1b[97;2;65u", want: protocol.KeyEvent{Action: protocol.KeyDown, Key: "A", Code: "KeyA", Text: "A", Modifiers: protocol.ModShift}},
	{name: "ctrl+c forwarded to remote page", raw: "\x1b[99;5u", want: protocol.KeyEvent{Action: protocol.KeyDown, Key: "c", Code: "KeyC", Modifiers: protocol.ModCtrl}},
	{name: "escape forwarded to remote page", raw: "\x1b[27u", want: protocol.KeyEvent{Action: protocol.KeyDown, Key: "Escape", Code: "Escape"}},
	{name: "enter with carriage return text", raw: "\x1b[13u", want: protocol.KeyEvent{Action: protocol.KeyDown, Key: "Enter", Code: "Enter", Text: "\r"}},
	{name: "arrow left with ctrl", raw: "\x1b[1;5D", want: protocol.KeyEvent{Action: protocol.KeyDown, Key: "ArrowLeft", Code: "ArrowLeft", Modifiers: protocol.ModCtrl}},
	{name: "delete key release", raw: "\x1b[3;1:3~", want: protocol.KeyEvent{Action: protocol.KeyUp, Key: "Delete", Code: "Delete"}},
}

func TestInputParserKittyKeyboardProtocol(t *testing.T) {
	for _, tc := range kittyKeyCases {
		t.Run(tc.name, func(t *testing.T) {
			p := term.NewInputParser()
			msgs, err := feedControlMessages(p, []byte(tc.raw))
			if err != nil {
				t.Fatalf("Feed() error = %v", err)
			}
			if len(msgs) != 1 || msgs[0].Type != protocol.MessageTypeKey || msgs[0].Key == nil {
				t.Fatalf("msgs = %+v, want 1 key message", msgs)
			}
			if got := *msgs[0].Key; got != tc.want {
				t.Fatalf("key = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestInputParserInterceptsCtrlBackslashWithoutLeaking(t *testing.T) {
	cases := []struct {
		name string
		raw  []byte
	}{
		{name: "legacy FS byte", raw: []byte{0x1c}},
		{name: "kitty ctrl+backslash press", raw: []byte("\x1b[92;5u")},
		{name: "kitty ctrl+backslash with event type 1", raw: []byte("\x1b[92;5:1u")},
		{name: "legacy ctrl+q byte", raw: []byte{0x11}},
		{name: "kitty ctrl+q press", raw: []byte("\x1b[113;5u")},
		{name: "kitty ctrl+q with event type 1", raw: []byte("\x1b[113;5:1u")},
		{name: "modifyOtherKeys ctrl+q", raw: []byte("\x1b[27;5;113~")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := term.NewInputParser()
			msgs, err := feedControlMessages(p, append([]byte("\x1b[97u"), tc.raw...))
			if !errors.Is(err, term.ErrExitRequested) {
				t.Fatalf("Feed() err = %v, want ErrExitRequested", err)
			}
			if len(msgs) != 1 || msgs[0].Key == nil || msgs[0].Key.Key != "a" {
				t.Fatalf("msgs = %+v, want only preceding 'a' without exit chord", msgs)
			}
		})
	}

	for _, raw := range []string{"\x1b[92;5:3u", "\x1b[113;5:3u"} {
		p := term.NewInputParser()
		msgs, err := feedControlMessages(p, []byte(raw))
		if err != nil {
			t.Fatalf("exit chord key release %q err = %v, want nil", raw, err)
		}
		if len(msgs) != 0 {
			t.Fatalf("exit chord key release %q leaked %+v", raw, msgs)
		}
	}

	p := term.NewInputParser()
	msgs, err := feedControlMessages(p, []byte("\x1b[113;6u"))
	if err != nil {
		t.Fatalf("Ctrl+Shift+Q err = %v, want nil", err)
	}
	if len(msgs) != 1 || msgs[0].Key == nil || msgs[0].Key.Key != "Q" {
		t.Fatalf("Ctrl+Shift+Q msgs = %+v, want forwarded Shift+Ctrl+Q", msgs)
	}
}

func TestInputParserLocalShortcutsAndSwallowedReleases(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want term.ShortcutKind
	}{
		{name: "ctrl+shift+l lowercase", raw: "\x1b[108;6u", want: term.ShortcutFocusAddressBar},
		{name: "ctrl+shift+l shifted", raw: "\x1b[108:76;6u", want: term.ShortcutFocusAddressBar},
		{name: "ctrl+shift+t", raw: "\x1b[116;6u", want: term.ShortcutNewTab},
		{name: "ctrl+shift+w", raw: "\x1b[119;6u", want: term.ShortcutCloseTab},
		{name: "ctrl+shift+p", raw: "\x1b[112;6u", want: term.ShortcutTogglePause},
		{name: "ctrl+tab kitty", raw: "\x1b[9;5u", want: term.ShortcutNextTab},
		{name: "ctrl+tab modifyOtherKeys", raw: "\x1b[27;5;9~", want: term.ShortcutNextTab},
		{name: "ctrl+shift+tab kitty", raw: "\x1b[9;6u", want: term.ShortcutPrevTab},
		{name: "ctrl+shift+tab csi Z", raw: "\x1b[1;6Z", want: term.ShortcutPrevTab},
		{name: "ctrl+= kitty", raw: "\x1b[61;5u", want: term.ShortcutZoomIn},
		{name: "ctrl+= modifyOtherKeys", raw: "\x1b[27;5;61~", want: term.ShortcutZoomIn},
		{name: "ctrl+shift+= kitty", raw: "\x1b[61:43;6u", want: term.ShortcutZoomIn},
		{name: "ctrl++ kitty", raw: "\x1b[43;5u", want: term.ShortcutZoomIn},
		{name: "ctrl+kp_add kitty", raw: "\x1b[57413;5u", want: term.ShortcutZoomIn},
		{name: "ctrl+- kitty", raw: "\x1b[45;5u", want: term.ShortcutZoomOut},
		{name: "ctrl+- modifyOtherKeys", raw: "\x1b[27;5;45~", want: term.ShortcutZoomOut},
		{name: "ctrl+kp_subtract kitty", raw: "\x1b[57412;5u", want: term.ShortcutZoomOut},
		{name: "ctrl+0 kitty", raw: "\x1b[48;5u", want: term.ShortcutZoomReset},
		{name: "ctrl+0 modifyOtherKeys", raw: "\x1b[27;5;48~", want: term.ShortcutZoomReset},
		{name: "ctrl+kp_0 kitty", raw: "\x1b[57399;5u", want: term.ShortcutZoomReset},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := term.NewInputParser()
			events, err := p.FeedEvents([]byte(tc.raw))
			if err != nil {
				t.Fatalf("FeedEvents() error = %v", err)
			}
			if len(events) != 1 || events[0].Kind != term.InputEventShortcut || events[0].Shortcut != tc.want {
				t.Fatalf("events = %+v, want single shortcut %v", events, tc.want)
			}
			if events[0].Control != nil {
				t.Fatalf("shortcut leaked control message: %+v", events[0].Control)
			}
		})
	}

	p := term.NewInputParser()
	events, err := p.FeedEvents([]byte("\x1b[108;6:3u\x1b[116;6:2u\x1b[9;5:3u\x1b[61;5:3u\x1b[45;5:3u\x1b[48;5:3u"))
	if err != nil {
		t.Fatalf("FeedEvents(releases) error = %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("shortcut release/repeat leaked events: %+v", events)
	}
}
