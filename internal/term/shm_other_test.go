//go:build !linux

package term_test

import (
	"errors"
	"testing"

	"github.com/lw396/termcast-browser/internal/term"
)

func TestSHMReturnsUnsupportedOnNonLinux(t *testing.T) {
	if _, err := term.NewSHMBuffer("/tb-test", 16); !errors.Is(err, term.ErrSHMUnsupported) {
		t.Fatalf("NewSHMBuffer() error = %v, want ErrSHMUnsupported", err)
	}
	if _, err := term.NewSHMPool(2, 16); !errors.Is(err, term.ErrSHMUnsupported) {
		t.Fatalf("NewSHMPool() error = %v, want ErrSHMUnsupported", err)
	}
}
