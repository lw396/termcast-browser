package term_test

import (
	"bytes"
	"errors"
	"testing"

	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/term"
)

var sgrMouseCases = []struct {
	name string
	raw  string
	want protocol.MouseEvent
}{
	{name: "left down", raw: "\x1b[<0;15;8M", want: protocol.MouseEvent{Action: protocol.MouseDown, Button: protocol.MouseButtonLeft, X: 15, Y: 8}},
	{name: "left up", raw: "\x1b[<0;15;8m", want: protocol.MouseEvent{Action: protocol.MouseUp, Button: protocol.MouseButtonLeft, X: 15, Y: 8}},
	{name: "middle down with ctrl+shift", raw: "\x1b[<21;4;9M", want: protocol.MouseEvent{
		Action: protocol.MouseDown, Button: protocol.MouseButtonMiddle, X: 4, Y: 9, Modifiers: protocol.ModShift | protocol.ModCtrl,
	}},
	{name: "right down with alt", raw: "\x1b[<10;20;12M", want: protocol.MouseEvent{
		Action: protocol.MouseDown, Button: protocol.MouseButtonRight, X: 20, Y: 12, Modifiers: protocol.ModAlt,
	}},
	{name: "hover move", raw: "\x1b[<35;11;22M", want: protocol.MouseEvent{Action: protocol.MouseMove, Button: protocol.MouseButtonNone, X: 11, Y: 22}},
	{name: "left drag", raw: "\x1b[<32;12;23M", want: protocol.MouseEvent{Action: protocol.MouseMove, Button: protocol.MouseButtonLeft, X: 12, Y: 23}},
	{name: "wheel up", raw: "\x1b[<64;30;10M", want: protocol.MouseEvent{Action: protocol.MouseWheel, Button: protocol.MouseButtonNone, X: 30, Y: 10, DeltaY: -120}},
	{name: "wheel down", raw: "\x1b[<65;30;10M", want: protocol.MouseEvent{Action: protocol.MouseWheel, Button: protocol.MouseButtonNone, X: 30, Y: 10, DeltaY: 120}},
}

func TestInputParserSGRMouseEvents(t *testing.T) {
	for _, tc := range sgrMouseCases {
		t.Run(tc.name, func(t *testing.T) {
			p := term.NewInputParser()
			msgs, err := feedControlMessages(p, []byte(tc.raw))
			if err != nil {
				t.Fatalf("Feed() error = %v", err)
			}
			if len(msgs) != 1 || msgs[0].Type != protocol.MessageTypeMouse || msgs[0].Mouse == nil {
				t.Fatalf("msgs = %+v, want 1 mouse message", msgs)
			}
			if got := *msgs[0].Mouse; got != tc.want {
				t.Fatalf("mouse = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestInputParserSGRMouseScalesCellsToPixelsUsingWinSize(t *testing.T) {
	p := term.NewInputParser()
	p.SetWinSize(term.WinSize{Cols: 100, Rows: 30, WidthPx: 1000, HeightPx: 600})

	msgs, err := feedControlMessages(p, []byte("\x1b[<0;15;8M"))
	if err != nil {
		t.Fatalf("Feed() error = %v", err)
	}
	if len(msgs) != 1 || msgs[0].Mouse == nil {
		t.Fatalf("msgs = %+v, want 1 mouse message", msgs)
	}
	if msgs[0].Mouse.X != 145 || msgs[0].Mouse.Y != 150 {
		t.Fatalf("pixel coords = (%v, %v), want (145, 150)", msgs[0].Mouse.X, msgs[0].Mouse.Y)
	}
}

func TestInputParserSGRMouseUsesFallbackCellSizeWhenPixelSizeOmitted(t *testing.T) {
	p := term.NewInputParser()
	p.SetWinSize(term.WinSize{Cols: 80, Rows: 24})
	p.SetTopBarRows(term.TopBarRows)

	msgs, err := feedControlMessages(p, []byte("\x1b[<0;15;5M"))
	if err != nil {
		t.Fatalf("Feed() error = %v", err)
	}
	if len(msgs) != 1 || msgs[0].Mouse == nil {
		t.Fatalf("msgs = %+v, want 1 mouse message", msgs)
	}
	if msgs[0].Mouse.X != 145 || msgs[0].Mouse.Y != 50 {
		t.Fatalf("fallback pixel coords = (%v, %v), want (145, 50)", msgs[0].Mouse.X, msgs[0].Mouse.Y)
	}
}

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

func TestInputParserLegacyKeysAndUTF8Text(t *testing.T) {
	p := term.NewInputParser()

	msgs, err := feedControlMessages(p, []byte{0x03})
	if err != nil {
		t.Fatalf("Feed(Ctrl+C) error = %v", err)
	}
	wantCtrlC := protocol.KeyEvent{Action: protocol.KeyDown, Key: "c", Code: "KeyC", Modifiers: protocol.ModCtrl}
	if len(msgs) != 1 || msgs[0].Key == nil || *msgs[0].Key != wantCtrlC {
		t.Fatalf("Ctrl+C msgs = %+v, want %+v", msgs, wantCtrlC)
	}

	msgs, err = feedControlMessages(p, []byte{0x1b})
	if err != nil {
		t.Fatalf("Feed(Esc) error = %v", err)
	}
	wantEsc := protocol.KeyEvent{Action: protocol.KeyDown, Key: "Escape", Code: "Escape"}
	if len(msgs) != 1 || msgs[0].Key == nil || *msgs[0].Key != wantEsc {
		t.Fatalf("Esc msgs = %+v, want %+v", msgs, wantEsc)
	}

	msgs, err = feedControlMessages(p, []byte("hi你"))
	if err != nil {
		t.Fatalf("Feed(utf8) error = %v", err)
	}
	if len(msgs) != 3 {
		t.Fatalf("utf8 msg count = %d, want 3 (%+v)", len(msgs), msgs)
	}
	if msgs[0].Key.Text != "h" || msgs[1].Key.Text != "i" || msgs[2].Key.Text != "你" {
		t.Fatalf("utf8 texts = %q %q %q, want h i 你", msgs[0].Key.Text, msgs[1].Key.Text, msgs[2].Key.Text)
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

func TestInputParserBuffersSplitSequencesAndIgnoresKittyReplies(t *testing.T) {
	p := term.NewInputParser()

	msgs, err := feedControlMessages(p, []byte("\x1b_Gi=1;OK\x1b\\\x1b[<0;1"))
	if err != nil {
		t.Fatalf("first Feed() error = %v", err)
	}
	if len(msgs) != 0 {
		t.Fatalf("first Feed() emitted %+v, want 0", msgs)
	}

	msgs, err = feedControlMessages(p, []byte("0;20M\x1b[97;"))
	if err != nil {
		t.Fatalf("second Feed() error = %v", err)
	}
	if len(msgs) != 1 || msgs[0].Mouse == nil || msgs[0].Mouse.X != 10 || msgs[0].Mouse.Y != 20 {
		t.Fatalf("second Feed() msgs = %+v, want mouse (10,20)", msgs)
	}

	msgs, err = feedControlMessages(p, []byte("5u"))
	if err != nil {
		t.Fatalf("third Feed() error = %v", err)
	}
	if len(msgs) != 1 || msgs[0].Key == nil || msgs[0].Key.Key != "a" || msgs[0].Key.Modifiers != protocol.ModCtrl {
		t.Fatalf("third Feed() msgs = %+v, want Ctrl+a", msgs)
	}
}

func TestInputParserTopBarMouseIsolationAndCanvasOffset(t *testing.T) {
	p := term.NewInputParser()
	p.SetWinSize(term.WinSize{Cols: 80, Rows: 24, WidthPx: 800, HeightPx: 480})
	p.SetTopBarRows(term.TopBarRows)

	events, err := p.FeedEvents([]byte("\x1b[<0;6;1M\x1b[<0;15;2M\x1b[<0;15;4M"))
	if err != nil {
		t.Fatalf("FeedEvents() error = %v", err)
	}
	if len(events) != 3 {
		t.Fatalf("event count = %d, want 3 (%+v)", len(events), events)
	}

	if events[0].Kind != term.InputEventTopBarMouse || events[0].Control != nil || events[0].Mouse == nil {
		t.Fatalf("row 1 event = %+v, want InputEventTopBarMouse without Control", events[0])
	}
	if events[0].Mouse.Col != 6 || events[0].Mouse.Row != 1 || events[0].Mouse.Action != protocol.MouseDown {
		t.Fatalf("row 1 mouse = %+v, want col=6 row=1 down", events[0].Mouse)
	}

	if events[1].Kind != term.InputEventTopBarMouse || events[1].Control != nil || events[1].Mouse == nil {
		t.Fatalf("row 2 event = %+v, want InputEventTopBarMouse without Control", events[1])
	}
	if events[1].Mouse.Col != 15 || events[1].Mouse.Row != 2 || events[1].Mouse.Action != protocol.MouseDown {
		t.Fatalf("row 2 mouse = %+v, want col=15 row=2 down", events[1].Mouse)
	}

	if events[2].Kind != term.InputEventControl || events[2].Control == nil || events[2].Control.Mouse == nil {
		t.Fatalf("row 4 event = %+v, want canvas InputEventControl", events[2])
	}
	if got := *events[2].Control.Mouse; got.X != 145 || got.Y != 30 {
		t.Fatalf("row 4 canvas coords = (%v, %v), want (145, 30)", got.X, got.Y)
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
	events, err := p.FeedEvents([]byte("\x1b[108;6:3u\x1b[116;6:2u\x1b[9;5:3u"))
	if err != nil {
		t.Fatalf("FeedEvents(releases) error = %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("shortcut release/repeat leaked events: %+v", events)
	}
}

func TestInputParserBracketedPasteSplitChunks(t *testing.T) {
	p := term.NewInputParser()

	events, err := p.FeedEvents([]byte("\x1b[200~https://example.com/"))
	if err != nil {
		t.Fatalf("first FeedEvents() error = %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("expected buffered paste, got %+v", events)
	}

	events, err = p.FeedEvents([]byte("中文\x1b[201~"))
	if err != nil {
		t.Fatalf("second FeedEvents() error = %v", err)
	}
	if len(events) != 1 || events[0].Kind != term.InputEventPaste || events[0].Paste != "https://example.com/中文" {
		t.Fatalf("events = %+v, want paste https://example.com/中文", events)
	}
}

func TestInputParserPlainBacktabAndUnterminatedStringSeqCap(t *testing.T) {
	p := term.NewInputParser()
	events, err := p.FeedEvents([]byte("\x1b[Z"))
	if err != nil {
		t.Fatalf("FeedEvents(CSI Z) error = %v", err)
	}
	if len(events) != 1 || events[0].Control == nil || events[0].Control.Key == nil {
		t.Fatalf("CSI Z events = %+v, want single key event", events)
	}
	k := events[0].Control.Key
	if k.Key != "Tab" || k.Modifiers != protocol.ModShift {
		t.Fatalf("CSI Z key = %+v, want Shift+Tab", k)
	}

	overflow := append([]byte("\x1b_G"), bytes.Repeat([]byte("a"), 5000)...)
	if _, err := p.FeedEvents(overflow); err != nil {
		t.Fatalf("FeedEvents(overflow APC) error = %v", err)
	}
	after, err := p.FeedEvents([]byte("x"))
	if err != nil || len(after) != 1 || after[0].Control == nil || after[0].Control.Key.Key != "x" {
		t.Fatalf("parser wedged after unterminated APC: events=%+v err=%v", after, err)
	}
}

func feedControlMessages(p *term.InputParser, data []byte) ([]protocol.ControlMessage, error) {
	events, err := p.FeedEvents(data)
	var msgs []protocol.ControlMessage
	for _, ev := range events {
		if ev.Control != nil {
			msgs = append(msgs, *ev.Control)
		}
	}
	return msgs, err
}
