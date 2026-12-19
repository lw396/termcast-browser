//go:build linux

package term

import (
	"bytes"
	"os"
	"testing"
	"time"
)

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
	if n != 0 || err != errProbeTimeout {
		t.Fatalf("readUntil(silent pipe) = (%d, %v), want (0, errProbeTimeout)", n, err)
	}
	cleanup()

	// Ensure subsequent reads on the pipe receive all data without any leaked goroutine stealing bytes.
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
