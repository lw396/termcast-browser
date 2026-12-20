//go:build unix

package term

import (
	"bytes"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/creack/pty"
)

func TestEnterProbeTTYDisablesAndRestoresCanonicalMode(t *testing.T) {
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Fatalf("pty.Open() error = %v", err)
	}
	t.Cleanup(func() {
		_ = tty.Close()
		_ = ptmx.Close()
	})

	restore := enterProbeTTY(tty)
	t.Cleanup(restore)

	if _, err := ptmx.Write([]byte("z")); err != nil {
		t.Fatalf("ptmx.Write(z) error = %v", err)
	}
	pr, cleanup := openProbeReader(tty)
	defer cleanup()

	buf := make([]byte, 8)
	n, err := pr.readUntil(t.Context(), time.Now().Add(time.Second), buf)
	if err != nil || string(buf[:n]) != "z" {
		t.Fatalf("readUntil(non-canonical byte) = (%q, %v), want (%q, nil)", string(buf[:n]), err, "z")
	}
	cleanup()

	restore()
	restore()

	if _, err := ptmx.Write([]byte("line\n")); err != nil {
		t.Fatalf("ptmx.Write(line) error = %v", err)
	}
	echoBuf := make([]byte, 16)
	_ = ptmx.SetReadDeadline(time.Now().Add(time.Second))
	en, err := ptmx.Read(echoBuf)
	if err != nil || !bytes.Contains(echoBuf[:en], []byte("line")) {
		t.Fatalf("restored PTY echo = (%q, %v), want echoed line", string(echoBuf[:en]), err)
	}
}

func TestProbeReaderTimeoutOnSilentPipeLeavesNoLeakedRead(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe() error = %v", err)
	}
	defer r.Close()
	defer w.Close()

	pr, cleanup := openProbeReader(r)
	defer cleanup()

	buf := make([]byte, 32)
	n, err := pr.readUntil(t.Context(), time.Now().Add(30*time.Millisecond), buf)
	if n != 0 || !errors.Is(err, errProbeTimeout) {
		t.Fatalf("readUntil(silent pipe) = (%d, %v), want (0, errProbeTimeout)", n, err)
	}
	cleanup()

	if _, err := w.Write([]byte("after-probe")); err != nil {
		t.Fatalf("pipe Write() error = %v", err)
	}
	got := make([]byte, 11)
	if _, err := r.Read(got); err != nil {
		t.Fatalf("pipe Read() after cleanup error = %v", err)
	}
	if !bytes.Equal(got, []byte("after-probe")) {
		t.Fatalf("read after probe = %q, want %q", got, "after-probe")
	}
}

func TestProbeReaderReadsAvailableDataFromPipe(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe() error = %v", err)
	}
	defer r.Close()
	defer w.Close()

	if _, err := w.Write([]byte("\x1b_Gi=31;OK\x1b\\")); err != nil {
		t.Fatalf("pipe Write() error = %v", err)
	}

	pr, cleanup := openProbeReader(r)
	defer cleanup()

	buf := make([]byte, 64)
	n, err := pr.readUntil(t.Context(), time.Now().Add(time.Second), buf)
	if err != nil {
		t.Fatalf("readUntil() error = %v", err)
	}
	if string(buf[:n]) != "\x1b_Gi=31;OK\x1b\\" {
		t.Fatalf("read = %q, want Kitty OK response", string(buf[:n]))
	}
}
