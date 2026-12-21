package term

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"sync"

	xterm "golang.org/x/term"
)

const (
	enterAltScreen        = "\x1b[?1049h"
	exitAltScreen         = "\x1b[?1049l"
	hideCursor            = "\x1b[?25l"
	showCursor            = "\x1b[?25h"
	enableKittyKeyboard   = "\x1b[>31u"
	disableKittyKey       = "\x1b[<u"
	enableSGRMouse        = "\x1b[?1002h\x1b[?1006h"
	disableSGRMouse       = "\x1b[?1006l\x1b[?1003l\x1b[?1002l\x1b[?1000l"
	enableBracketedPaste  = "\x1b[?2004h"
	disableBracketedPaste = "\x1b[?2004l"

	terminalEnterSeq = enterAltScreen + hideCursor + enableKittyKeyboard + enableSGRMouse + enableBracketedPaste
	terminalExitSeq  = kittyClearAll + disableBracketedPaste + disableSGRMouse + disableKittyKey + showCursor + exitAltScreen
)

type fdProvider interface {
	Fd() uintptr
}

func IsTerminalWriter(w io.Writer) bool {
	if w == nil {
		return false
	}
	fp, ok := w.(fdProvider)
	if !ok {
		return false
	}
	return xterm.IsTerminal(int(fp.Fd()))
}

func isTerminalReader(r io.Reader) bool {
	if r == nil {
		return false
	}
	fp, ok := r.(fdProvider)
	if !ok {
		return false
	}
	return xterm.IsTerminal(int(fp.Fd()))
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

type Terminal struct {
	in         io.Reader
	out        io.Writer
	rawFD      int
	savedState *xterm.State
	closeOnce  sync.Once
}

func Open(in io.Reader, out io.Writer) (*Terminal, error) {
	var synced io.Writer
	if out != nil {
		synced = &syncWriter{w: out}
	}
	t := &Terminal{
		in:    in,
		out:   synced,
		rawFD: -1,
	}

	if err := t.enterRawMode(); err != nil {
		return nil, err
	}
	if t.out != nil {
		if _, err := io.WriteString(t.out, terminalEnterSeq); err != nil {
			_ = t.restoreRawMode()
			return nil, fmt.Errorf("term: write enter sequences: %w", err)
		}
	}
	return t, nil
}

func (t *Terminal) Out() io.Writer {
	return t.out
}

func FormatOSC52(text string) string {
	return "\x1b]52;c;" + base64.StdEncoding.EncodeToString([]byte(text)) + "\x07"
}

func WriteClipboardOSC52(out io.Writer, text string) error {
	if out == nil || text == "" {
		return nil
	}
	_, err := io.WriteString(out, FormatOSC52(text))
	return err
}

func (t *Terminal) Close() error {
	var closeErr error
	t.closeOnce.Do(func() {
		var writeErr error
		if t.out != nil {
			if _, err := io.WriteString(t.out, terminalExitSeq); err != nil {
				writeErr = fmt.Errorf("term: write restore sequences: %w", err)
			}
		}
		restoreErr := t.restoreRawMode()
		closeErr = errors.Join(writeErr, restoreErr)
	})
	return closeErr
}

func (t *Terminal) enterRawMode() error {
	fp, ok := t.in.(fdProvider)
	if !ok {
		return nil
	}
	fd := int(fp.Fd())
	if !xterm.IsTerminal(fd) {
		return nil
	}
	state, err := xterm.MakeRaw(fd)
	if err != nil {
		return fmt.Errorf("term: make raw: %w", err)
	}
	t.rawFD = fd
	t.savedState = state
	return nil
}

func (t *Terminal) restoreRawMode() error {
	if t.savedState == nil || t.rawFD < 0 {
		return nil
	}
	err := xterm.Restore(t.rawFD, t.savedState)
	t.savedState = nil
	t.rawFD = -1
	if err != nil {
		return fmt.Errorf("term: restore raw mode: %w", err)
	}
	return nil
}
