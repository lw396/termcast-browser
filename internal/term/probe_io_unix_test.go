//go:build unix

package term_test

import (
	"bytes"
	"io"
	"os"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/lw396/termcast-browser/internal/term"
)

func TestProbeTTYEntersAndRestoresCanonicalMode(t *testing.T) {
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Fatalf("pty.Open() error = %v", err)
	}
	t.Cleanup(func() {
		_ = tty.Close()
		_ = ptmx.Close()
	})

	done := make(chan error, 1)
	go func() {
		// Answer first Kitty query without a newline so canonical mode would stall.
		buf := make([]byte, 512)
		_ = ptmx.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := ptmx.Read(buf); err != nil {
			done <- err
			return
		}
		_, err := ptmx.Write([]byte("\x1b_Gi=31;OK\x1b\\"))
		done <- err
	}()

	r := term.NewRenderer(tty)
	r.SetProbeTimeout(300 * time.Millisecond)
	t.Cleanup(func() { _ = r.Close() })

	res, err := r.Probe(t.Context(), tty)
	if err != nil {
		t.Fatalf("Probe() error = %v", err)
	}
	if respErr := <-done; respErr != nil {
		t.Fatalf("pty responder error = %v", respErr)
	}
	if res.Mode != term.GraphicsModeSHM && res.Mode != term.GraphicsModeFile && res.Mode != term.GraphicsModeInline {
		t.Fatalf("unexpected probe mode %q", res.Mode)
	}

	if _, err := ptmx.Write([]byte("line\n")); err != nil {
		t.Fatalf("ptmx.Write(line) error = %v", err)
	}
	echoBuf := make([]byte, 32)
	_ = ptmx.SetReadDeadline(time.Now().Add(time.Second))
	en, err := ptmx.Read(echoBuf)
	if err != nil || !bytes.Contains(echoBuf[:en], []byte("line")) {
		t.Fatalf("restored PTY echo = (%q, %v), want echoed line", string(echoBuf[:en]), err)
	}
}

func TestProbeTimeoutOnSilentPipePreservesSubsequentInput(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe() error = %v", err)
	}
	defer r.Close()
	defer w.Close()

	renderer := term.NewRenderer(io.Discard)
	renderer.SetProbeTimeout(30 * time.Millisecond)
	t.Cleanup(func() { _ = renderer.Close() })

	res, err := renderer.Probe(t.Context(), r)
	if err != nil {
		t.Fatalf("Probe() error = %v", err)
	}
	if res.Mode != term.GraphicsModeInline {
		t.Fatalf("Probe(silent pipe) mode = %q, want %q", res.Mode, term.GraphicsModeInline)
	}

	if _, err := w.Write([]byte("after-probe")); err != nil {
		t.Fatalf("pipe Write() error = %v", err)
	}
	got := make([]byte, 11)
	if _, err := io.ReadFull(res.Input, got); err != nil {
		t.Fatalf("ReadFull(res.Input) error = %v", err)
	}
	if !bytes.Equal(got, []byte("after-probe")) {
		t.Fatalf("read after probe = %q, want %q", got, "after-probe")
	}
}
