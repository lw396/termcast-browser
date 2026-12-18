package serve

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultSocketPath(t *testing.T) {
	t.Run("prefers XDG_RUNTIME_DIR", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("XDG_RUNTIME_DIR", dir)

		got := DefaultSocketPath()
		want := filepath.Join(dir, "termcast-browser.sock")
		if got != want {
			t.Fatalf("DefaultSocketPath() = %q, want %q", got, want)
		}
	})

	t.Run("falls back to temp dir with uid", func(t *testing.T) {
		t.Setenv("XDG_RUNTIME_DIR", "")

		got := DefaultSocketPath()
		if !strings.HasPrefix(filepath.Base(got), "termcast-browser-") || !strings.HasSuffix(got, ".sock") {
			t.Fatalf("unexpected fallback socket path: %q", got)
		}
	})
}

func TestDefaultProfileDir(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dir)

	got := DefaultProfileDir()
	want := filepath.Join(dir, "termcast-browser", "profile")
	if got != want {
		t.Fatalf("DefaultProfileDir() = %q, want %q", got, want)
	}
}
