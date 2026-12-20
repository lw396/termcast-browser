package chrome_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lw396/termcast-browser/internal/chrome"
)

func TestDiscoverBinaryInPriority(t *testing.T) {
	t.Run("prefers native PATH chrome over playwright", func(t *testing.T) {
		root := t.TempDir()
		binDir, pwDir := filepath.Join(root, "bin"), filepath.Join(root, "ms-playwright")
		want := writeFakeExecutable(t, filepath.Join(binDir, "google-chrome"), "#!/bin/sh\nexit 0\n")
		writeFakeExecutable(t, filepath.Join(pwDir, "chromium-1248", "chrome-linux64", "chrome"), "#!/bin/sh\nexit 0\n")
		assertDiscoveredBinary(t, chrome.DiscoveryOptions{PathEnv: binDir, PlaywrightDirs: []string{pwDir}}, want)
	})

	t.Run("prefers newest playwright revision over snap wrapper", func(t *testing.T) {
		root := t.TempDir()
		binDir, pwDir := filepath.Join(root, "bin"), filepath.Join(root, "ms-playwright")
		writeFakeExecutable(t, filepath.Join(binDir, "chromium-browser"), "#!/bin/sh\nexec /snap/bin/chromium \"$@\"\n")
		writeFakeExecutable(t, filepath.Join(pwDir, "chromium-1200", "chrome-linux64", "chrome"), "#!/bin/sh\nexit 0\n")
		want := writeFakeExecutable(t, filepath.Join(pwDir, "chromium-1248", "chrome-linux64", "chrome"), "#!/bin/sh\nexit 0\n")
		assertDiscoveredBinary(t, chrome.DiscoveryOptions{PathEnv: binDir, PlaywrightDirs: []string{pwDir}}, want)
	})

	t.Run("falls back to snap wrapper when no other binary exists", func(t *testing.T) {
		binDir := filepath.Join(t.TempDir(), "bin")
		want := writeFakeExecutable(t, filepath.Join(binDir, "chromium-browser"), "#!/bin/sh\nexec /snap/bin/chromium \"$@\"\n")
		assertDiscoveredBinary(t, chrome.DiscoveryOptions{PathEnv: binDir}, want)
	})

	t.Run("prefers managed user-space chrome over snap wrapper and picks newest version", func(t *testing.T) {
		root := t.TempDir()
		binDir := filepath.Join(root, "bin")
		managedDir := filepath.Join(root, "browsers")
		writeFakeExecutable(t, filepath.Join(binDir, "chromium-browser"), "#!/bin/sh\nexec /snap/bin/chromium \"$@\"\n")
		writeFakeExecutable(t, filepath.Join(managedDir, "chrome-130.0.6723.91", "chrome-linux64", "chrome"), "#!/bin/sh\nexit 0\n")
		want := writeFakeExecutable(t, filepath.Join(managedDir, "chrome-131.0.6778.204", "chrome-linux64", "chrome"), "#!/bin/sh\nexit 0\n")

		match, err := chrome.DiscoverBinaryDetailedIn(chrome.DiscoveryOptions{
			PathEnv:     binDir,
			ManagedDirs: []string{managedDir},
		})
		if err != nil {
			t.Fatalf("DiscoverBinaryDetailedIn() error = %v", err)
		}
		if match.Path != want || match.Source != chrome.BinarySourceManaged {
			t.Fatalf("DiscoverBinaryDetailedIn() = %+v, want path=%q source=%q", match, want, chrome.BinarySourceManaged)
		}
	})

	t.Run("prefers playwright over managed user-space chrome", func(t *testing.T) {
		root := t.TempDir()
		pwDir := filepath.Join(root, "ms-playwright")
		managedDir := filepath.Join(root, "browsers")
		want := writeFakeExecutable(t, filepath.Join(pwDir, "chromium-1248", "chrome-linux64", "chrome"), "#!/bin/sh\nexit 0\n")
		writeFakeExecutable(t, filepath.Join(managedDir, "chrome-131.0.6778.204", "chrome-linux64", "chrome"), "#!/bin/sh\nexit 0\n")

		assertDiscoveredBinary(t, chrome.DiscoveryOptions{
			PathEnv:        t.TempDir(),
			PlaywrightDirs: []string{pwDir},
			ManagedDirs:    []string{managedDir},
		}, want)
	})

	t.Run("returns error when no browser binary exists", func(t *testing.T) {
		_, err := chrome.DiscoverBinaryIn(chrome.DiscoveryOptions{
			PathEnv:        t.TempDir(),
			PlaywrightDirs: []string{t.TempDir()},
		})
		if err == nil {
			t.Fatal("DiscoverBinaryIn() error = nil, want error")
		}
	})
}

func TestExternalCDPResolutionViaVersionEndpoint(t *testing.T) {
	wantWS := "ws://127.0.0.1:9999/devtools/browser/fake-id"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/json/version" {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprintf(w, `{"webSocketDebuggerUrl":%q}`, wantWS)
	}))
	defer srv.Close()

	proc := chrome.NewProcess(chrome.ProcessConfig{ExternalCDPURL: strings.TrimPrefix(srv.URL, "http://")})
	t.Cleanup(func() { _ = proc.Close() })
	if err := proc.Start(t.Context()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if proc.BrowserWSURL() != wantWS {
		t.Fatalf("BrowserWSURL() = %q, want %q", proc.BrowserWSURL(), wantWS)
	}
}

func assertDiscoveredBinary(t *testing.T, opts chrome.DiscoveryOptions, want string) {
	t.Helper()
	got, err := chrome.DiscoverBinaryIn(opts)
	if err != nil {
		t.Fatalf("DiscoverBinaryIn() error = %v", err)
	}
	if got != want {
		t.Fatalf("DiscoverBinaryIn() = %q, want %q", got, want)
	}
}

func writeFakeExecutable(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll(%s) error = %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatalf("WriteFile(%s) error = %v", path, err)
	}
	return path
}
