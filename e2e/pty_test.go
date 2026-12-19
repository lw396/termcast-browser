//go:build unix

package e2e

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
)

func TestPTYStartResizeAndIO(t *testing.T) {
	initial := pty.Winsize{Rows: 24, Cols: 80, X: 960, Y: 480}
	proc, err := StartPTY(t.Context(), PTYConfig{
		Command: "/bin/sh",
		Args:    []string{"-c", "read line; printf 'ECHO:%s\\n' \"$line\""},
		Size:    initial,
	})
	if err != nil {
		t.Fatalf("StartPTY() error = %v", err)
	}
	defer proc.Close()

	gotSize, err := proc.Size()
	if err != nil {
		t.Fatalf("Size() error = %v", err)
	}
	if gotSize != initial {
		t.Fatalf("initial Size() = %+v, want %+v", gotSize, initial)
	}

	resized := pty.Winsize{Rows: 40, Cols: 120, X: 1440, Y: 800}
	if err := proc.Resize(resized); err != nil {
		t.Fatalf("Resize() error = %v", err)
	}

	gotResized, err := proc.Size()
	if err != nil {
		t.Fatalf("Size() after resize error = %v", err)
	}
	if gotResized != resized {
		t.Fatalf("resized Size() = %+v, want %+v", gotResized, resized)
	}

	if _, err := proc.Write([]byte("ping-pty\n")); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	if err := proc.Wait(t.Context()); err != nil {
		t.Fatalf("Wait() error = %v", err)
	}

	waitForCondition(t, 2*time.Second, func() error {
		if strings.Contains(proc.Output(), "ECHO:ping-pty") {
			return nil
		}
		return fmt.Errorf("expected PTY output to contain ECHO:ping-pty, got %q", proc.Output())
	})
}
