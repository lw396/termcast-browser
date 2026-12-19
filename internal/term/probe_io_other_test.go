//go:build !linux

package term

import (
	"bytes"
	"testing"
	"time"
)

func TestProbeReaderReadsBytesReader(t *testing.T) {
	pr, cleanup := openProbeReader(bytes.NewReader([]byte("\x1b_Gi=31;OK\x1b\\")))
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
