package term_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/creack/pty"
	"github.com/lw396/termcast-browser/internal/term"
	"golang.org/x/sys/unix"
)

func TestTerminalOpenAndCloseEmitProtocolSequencesIdempotently(t *testing.T) {
	var out bytes.Buffer
	trm, err := term.Open(strings.NewReader(""), &out)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}

	enter := out.String()
	for _, want := range []string{"\x1b[?1049h", "\x1b[?25l", "\x1b[>31u", "\x1b[?1002h", "\x1b[?1006h", "\x1b[?2004h"} {
		if !strings.Contains(enter, want) {
			t.Fatalf("Open() output %q missing %q", enter, want)
		}
	}

	out.Reset()
	if err := trm.Close(); err != nil {
		t.Fatalf("first Close() error = %v", err)
	}
	exit := out.String()
	for _, want := range []string{"\x1b_Ga=d,d=a,q=2\x1b\\", "\x1b[?2004l", "\x1b[?1006l", "\x1b[?1003l", "\x1b[?1000l", "\x1b[<u", "\x1b[?25h", "\x1b[?1049l"} {
		if !strings.Contains(exit, want) {
			t.Fatalf("Close() output %q missing %q", exit, want)
		}
	}

	out.Reset()
	if err := trm.Close(); err != nil {
		t.Fatalf("second Close() error = %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("second Close() unexpectedly wrote %q", out.String())
	}
}

func TestTerminalOpenEntersRawModeAndCloseRestoresPTYTermios(t *testing.T) {
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Fatalf("pty.Open() error = %v", err)
	}
	t.Cleanup(func() {
		_ = tty.Close()
		_ = ptmx.Close()
	})

	before, err := unix.IoctlGetTermios(int(tty.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatalf("IoctlGetTermios(before) error = %v", err)
	}
	if before.Lflag&unix.ICANON == 0 || before.Lflag&unix.ECHO == 0 {
		t.Fatalf("expected canonical+echo initial termios, got lflag=%#x", before.Lflag)
	}

	var out bytes.Buffer
	trm, err := term.Open(tty, &out)
	if err != nil {
		t.Fatalf("Open(tty) error = %v", err)
	}

	during, err := unix.IoctlGetTermios(int(tty.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatalf("IoctlGetTermios(during) error = %v", err)
	}
	if during.Lflag&(unix.ICANON|unix.ECHO|unix.ISIG) != 0 {
		t.Fatalf("expected raw mode during Open, got lflag=%#x", during.Lflag)
	}

	if err := trm.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	after, err := unix.IoctlGetTermios(int(tty.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatalf("IoctlGetTermios(after) error = %v", err)
	}
	if after.Lflag != before.Lflag || after.Iflag != before.Iflag || after.Oflag != before.Oflag {
		t.Fatalf("termios not restored: before=(I:%#x O:%#x L:%#x) after=(I:%#x O:%#x L:%#x)",
			before.Iflag, before.Oflag, before.Lflag, after.Iflag, after.Oflag, after.Lflag)
	}
}

func TestWriteClipboardOSC52EmitsValidSequence(t *testing.T) {
	var out bytes.Buffer
	if err := term.WriteClipboardOSC52(&out, ""); err != nil {
		t.Fatalf("WriteClipboardOSC52(empty) error = %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("empty clipboard unexpectedly wrote %q", out.String())
	}

	if err := term.WriteClipboardOSC52(&out, "hello"); err != nil {
		t.Fatalf("WriteClipboardOSC52(hello) error = %v", err)
	}
	if got, want := out.String(), "\x1b]52;c;aGVsbG8=\x07"; got != want {
		t.Fatalf("OSC 52(hello) = %q, want %q", got, want)
	}

	out.Reset()
	if err := term.WriteClipboardOSC52(&out, "你好\nworld!"); err != nil {
		t.Fatalf("WriteClipboardOSC52(utf8) error = %v", err)
	}
	if got, want := out.String(), "\x1b]52;c;5L2g5aW9CndvcmxkIQ==\x07"; got != want {
		t.Fatalf("OSC 52(utf8) = %q, want %q", got, want)
	}
}
