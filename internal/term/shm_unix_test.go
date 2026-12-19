//go:build unix

package term_test

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lw396/termcast-browser/internal/term"
)

func TestSHMBufferCreateWriteReadAndUnlink(t *testing.T) {
	if _, err := os.Stat("/dev/shm"); err != nil {
		t.Skip("/dev/shm unavailable on this platform")
	}

	name := fmt.Sprintf("/tb-test-%d-buf", os.Getpid())
	buf, err := term.NewSHMBuffer(name, 16)
	if err != nil {
		t.Fatalf("NewSHMBuffer() error = %v", err)
	}
	if buf.Name() != name {
		t.Fatalf("Name() = %q, want %q", buf.Name(), name)
	}
	if len(buf.Bytes()) != 16 {
		t.Fatalf("len(Bytes()) = %d, want 16", len(buf.Bytes()))
	}

	payload := []byte("0123456789abcdef")
	copy(buf.Bytes(), payload)

	shmPath := filepath.Join("/dev/shm", strings.TrimPrefix(buf.Name(), "/"))
	got, err := os.ReadFile(shmPath)
	if err != nil {
		t.Fatalf("ReadFile(%s) error = %v", shmPath, err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("shm bytes = %q, want %q", got, payload)
	}

	if err := buf.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if err := buf.Close(); err != nil {
		t.Fatalf("second Close() error = %v", err)
	}
	if _, err := os.Stat(shmPath); !os.IsNotExist(err) {
		t.Fatalf("shm path %s still exists after Close(), err = %v", shmPath, err)
	}
}

func TestSHMBufferValidation(t *testing.T) {
	cases := []struct {
		name string
		size int
	}{
		{name: "", size: 16},
		{name: "/", size: 16},
		{name: "/bad/nested", size: 16},
		{name: "/..", size: 16},
		{name: "/tb-zero", size: 0},
		{name: "/tb-neg", size: -4},
	}
	for _, tc := range cases {
		if buf, err := term.NewSHMBuffer(tc.name, tc.size); err == nil {
			_ = buf.Close()
			t.Errorf("NewSHMBuffer(%q, %d) succeeded, want error", tc.name, tc.size)
		}
	}
}

func TestSHMPoolRingReuseSurvivesTerminalUnlinkAndCleansUp(t *testing.T) {
	if _, err := os.Stat("/dev/shm"); err != nil {
		t.Skip("/dev/shm unavailable on this platform")
	}

	pool, err := term.NewSHMPool(3, 16)
	if err != nil {
		t.Fatalf("NewSHMPool() error = %v", err)
	}
	defer pool.Close()

	var seenNames []string
	for i := range 7 {
		frame := bytes.Repeat([]byte{byte('A' + i)}, 16)
		name, err := pool.WriteFrame(frame)
		if err != nil {
			t.Fatalf("WriteFrame(%d) error = %v", i, err)
		}
		seenNames = append(seenNames, name)

		shmPath := filepath.Join("/dev/shm", strings.TrimPrefix(name, "/"))
		got, err := os.ReadFile(shmPath)
		if err != nil {
			t.Fatalf("ReadFile(%s) error = %v", shmPath, err)
		}
		if !bytes.Equal(got, frame) {
			t.Fatalf("frame %d bytes = %q, want %q", i, got, frame)
		}
		// Simulate Kitty/Ghostty unlinking the SHM object right after reading.
		if i < 5 {
			if err := os.Remove(shmPath); err != nil {
				t.Fatalf("simulated terminal unlink %s: %v", shmPath, err)
			}
		}
	}

	if err := pool.Close(); err != nil {
		t.Fatalf("pool.Close() error = %v", err)
	}
	if err := pool.Close(); err != nil {
		t.Fatalf("second pool.Close() error = %v", err)
	}
	for _, name := range seenNames {
		shmPath := filepath.Join("/dev/shm", strings.TrimPrefix(name, "/"))
		if _, err := os.Stat(shmPath); !os.IsNotExist(err) {
			t.Fatalf("published shm %s leaked after Close(), err = %v", shmPath, err)
		}
	}
	assertNoLeakedPoolFiles(t, pool.Prefix())
}

func TestSHMPoolResizesAndUnlinksStaleFrames(t *testing.T) {
	if _, err := os.Stat("/dev/shm"); err != nil {
		t.Skip("/dev/shm unavailable on this platform")
	}

	pool, err := term.NewSHMPool(2, 8)
	if err != nil {
		t.Fatalf("NewSHMPool() error = %v", err)
	}
	defer pool.Close()

	first, err := pool.WriteFrame([]byte("12345678"))
	if err != nil {
		t.Fatalf("WriteFrame(1) error = %v", err)
	}
	if _, err := pool.WriteFrame([]byte("abcdefgh")); err != nil {
		t.Fatalf("WriteFrame(2) error = %v", err)
	}
	// Wrap around to slot 0 without terminal unlinking first -> first must be cleaned up.
	if _, err := pool.WriteFrame([]byte("ABCDEFGH")); err != nil {
		t.Fatalf("WriteFrame(3) error = %v", err)
	}
	firstPath := filepath.Join("/dev/shm", strings.TrimPrefix(first, "/"))
	if _, err := os.Stat(firstPath); !os.IsNotExist(err) {
		t.Fatalf("stale unconsumed frame %s still exists after ring wrap", firstPath)
	}

	// Resize to a larger frame.
	big := bytes.Repeat([]byte{0x42}, 32)
	bigName, err := pool.WriteFrame(big)
	if err != nil {
		t.Fatalf("WriteFrame(resized) error = %v", err)
	}
	bigPath := filepath.Join("/dev/shm", strings.TrimPrefix(bigName, "/"))
	got, err := os.ReadFile(bigPath)
	if err != nil {
		t.Fatalf("ReadFile(resized) error = %v", err)
	}
	if !bytes.Equal(got, big) {
		t.Fatalf("resized frame mismatch: got %d bytes, want %d", len(got), len(big))
	}

	if err := pool.Close(); err != nil {
		t.Fatalf("pool.Close() error = %v", err)
	}
	assertNoLeakedPoolFiles(t, pool.Prefix())
}

func assertNoLeakedPoolFiles(t *testing.T, prefix string) {
	t.Helper()
	entries, err := os.ReadDir("/dev/shm")
	if err != nil {
		t.Fatalf("ReadDir(/dev/shm) error = %v", err)
	}
	for _, entry := range entries {
		if strings.Contains(entry.Name(), prefix) {
			t.Fatalf("leaked shm entry in /dev/shm: %s", entry.Name())
		}
	}
}
