package term_test

import (
	"errors"
	"testing"

	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/term"
)

func TestInputParserSGRMouseEvents(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want protocol.MouseEvent
	}{
		{
			name: "left down",
			raw:  "\x1b[<0;15;8M",
			want: protocol.MouseEvent{Action: protocol.MouseDown, Button: protocol.MouseButtonLeft, X: 15, Y: 8},
		},
		{
			name: "left up",
			raw:  "\x1b[<0;15;8m",
			want: protocol.MouseEvent{Action: protocol.MouseUp, Button: protocol.MouseButtonLeft, X: 15, Y: 8},
		},
		{
			name: "middle down with ctrl+shift",
			raw:  "\x1b[<21;4;9M",
			want: protocol.MouseEvent{
				Action:    protocol.MouseDown,
				Button:    protocol.MouseButtonMiddle,
				X:         4,
				Y:         9,
				Modifiers: protocol.ModShift | protocol.ModCtrl,
			},
		},
		{
			name: "right down with alt",
			raw:  "\x1b[<10;20;12M",
			want: protocol.MouseEvent{
				Action:    protocol.MouseDown,
				Button:    protocol.MouseButtonRight,
				X:         20,
				Y:         12,
				Modifiers: protocol.ModAlt,
			},
		},
		{
			name: "hover move",
			raw:  "\x1b[<35;11;22M",
			want: protocol.MouseEvent{Action: protocol.MouseMove, Button: protocol.MouseButtonNone, X: 11, Y: 22},
		},
		{
			name: "left drag",
			raw:  "\x1b[<32;12;23M",
			want: protocol.MouseEvent{Action: protocol.MouseMove, Button: protocol.MouseButtonLeft, X: 12, Y: 23},
		},
		{
			name: "wheel up",
			raw:  "\x1b[<64;30;10M",
			want: protocol.MouseEvent{Action: protocol.MouseWheel, Button: protocol.MouseButtonNone, X: 30, Y: 10, DeltaY: -120},
		},
		{
			name: "wheel down",
			raw:  "\x1b[<65;30;10M",
			want: protocol.MouseEvent{Action: protocol.MouseWheel, Button: protocol.MouseButtonNone, X: 30, Y: 10, DeltaY: 120},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := term.NewInputParser()
			msgs, err := p.Feed([]byte(tc.raw))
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

	msgs, err := p.Feed([]byte("\x1b[<0;15;8M"))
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

func TestInputParserKittyKeyboardProtocol(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want protocol.KeyEvent
	}{
		{
			name: "plain key down",
			raw:  "\x1b[97u",
			want: protocol.KeyEvent{Action: protocol.KeyDown, Key: "a", Code: "KeyA", Text: "a"},
		},
		{
			name: "key repeat",
			raw:  "\x1b[97;1:2u",
			want: protocol.KeyEvent{Action: protocol.KeyRepeat, Key: "a", Code: "KeyA", Text: "a"},
		},
		{
			name: "key release",
			raw:  "\x1b[97;1:3u",
			want: protocol.KeyEvent{Action: protocol.KeyUp, Key: "a", Code: "KeyA"},
		},
		{
			name: "shifted alternate key",
			raw:  "\x1b[97:65;2u",
			want: protocol.KeyEvent{Action: protocol.KeyDown, Key: "A", Code: "KeyA", Text: "A", Modifiers: protocol.ModShift},
		},
		{
			name: "explicit text codepoints",
			raw:  "\x1b[97;2;65u",
			want: protocol.KeyEvent{Action: protocol.KeyDown, Key: "A", Code: "KeyA", Text: "A", Modifiers: protocol.ModShift},
		},
		{
			name: "ctrl+c forwarded to remote page",
			raw:  "\x1b[99;5u",
			want: protocol.KeyEvent{Action: protocol.KeyDown, Key: "c", Code: "KeyC", Modifiers: protocol.ModCtrl},
		},
		{
			name: "escape forwarded to remote page",
			raw:  "\x1b[27u",
			want: protocol.KeyEvent{Action: protocol.KeyDown, Key: "Escape", Code: "Escape"},
		},
		{
			name: "enter with carriage return text",
			raw:  "\x1b[13u",
			want: protocol.KeyEvent{Action: protocol.KeyDown, Key: "Enter", Code: "Enter", Text: "\r"},
		},
		{
			name: "arrow left with ctrl",
			raw:  "\x1b[1;5D",
			want: protocol.KeyEvent{Action: protocol.KeyDown, Key: "ArrowLeft", Code: "ArrowLeft", Modifiers: protocol.ModCtrl},
		},
		{
			name: "delete key release",
			raw:  "\x1b[3;1:3~",
			want: protocol.KeyEvent{Action: protocol.KeyUp, Key: "Delete", Code: "Delete"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := term.NewInputParser()
			msgs, err := p.Feed([]byte(tc.raw))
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

	msgs, err := p.Feed([]byte{0x03})
	if err != nil {
		t.Fatalf("Feed(Ctrl+C) error = %v", err)
	}
	wantCtrlC := protocol.KeyEvent{Action: protocol.KeyDown, Key: "c", Code: "KeyC", Modifiers: protocol.ModCtrl}
	if len(msgs) != 1 || msgs[0].Key == nil || *msgs[0].Key != wantCtrlC {
		t.Fatalf("Ctrl+C msgs = %+v, want %+v", msgs, wantCtrlC)
	}

	msgs, err = p.Feed([]byte{0x1b})
	if err != nil {
		t.Fatalf("Feed(Esc) error = %v", err)
	}
	wantEsc := protocol.KeyEvent{Action: protocol.KeyDown, Key: "Escape", Code: "Escape"}
	if len(msgs) != 1 || msgs[0].Key == nil || *msgs[0].Key != wantEsc {
		t.Fatalf("Esc msgs = %+v, want %+v", msgs, wantEsc)
	}

	msgs, err = p.Feed([]byte("hi你"))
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
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := term.NewInputParser()
			msgs, err := p.Feed(append([]byte("\x1b[97u"), tc.raw...))
			if !errors.Is(err, term.ErrExitRequested) {
				t.Fatalf("Feed() err = %v, want ErrExitRequested", err)
			}
			if len(msgs) != 1 || msgs[0].Key == nil || msgs[0].Key.Key != "a" {
				t.Fatalf("msgs = %+v, want only preceding 'a' without Ctrl+\\", msgs)
			}
		})
	}

	p := term.NewInputParser()
	msgs, err := p.Feed([]byte("\x1b[92;5:3u"))
	if err != nil {
		t.Fatalf("Ctrl+\\ key release err = %v, want nil", err)
	}
	if len(msgs) != 0 {
		t.Fatalf("Ctrl+\\ key release leaked %+v", msgs)
	}
}

func TestInputParserBuffersSplitSequencesAndIgnoresKittyReplies(t *testing.T) {
	p := term.NewInputParser()

	msgs, err := p.Feed([]byte("\x1b_Gi=1;OK\x1b\\\x1b[<0;1"))
	if err != nil {
		t.Fatalf("first Feed() error = %v", err)
	}
	if len(msgs) != 0 {
		t.Fatalf("first Feed() emitted %+v, want 0", msgs)
	}

	msgs, err = p.Feed([]byte("0;20M\x1b[97;"))
	if err != nil {
		t.Fatalf("second Feed() error = %v", err)
	}
	if len(msgs) != 1 || msgs[0].Mouse == nil || msgs[0].Mouse.X != 10 || msgs[0].Mouse.Y != 20 {
		t.Fatalf("second Feed() msgs = %+v, want mouse (10,20)", msgs)
	}

	msgs, err = p.Feed([]byte("5u"))
	if err != nil {
		t.Fatalf("third Feed() error = %v", err)
	}
	if len(msgs) != 1 || msgs[0].Key == nil || msgs[0].Key.Key != "a" || msgs[0].Key.Modifiers != protocol.ModCtrl {
		t.Fatalf("third Feed() msgs = %+v, want Ctrl+a", msgs)
	}
}
