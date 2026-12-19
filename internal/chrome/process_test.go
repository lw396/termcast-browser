package chrome_test

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
)

func TestDiscoverBinaryInPriority(t *testing.T) {
	t.Run("prefers native PATH chrome over playwright", func(t *testing.T) {
		root := t.TempDir()
		binDir := filepath.Join(root, "bin")
		pwDir := filepath.Join(root, "ms-playwright")
		nativeChrome := writeFakeExecutable(t, filepath.Join(binDir, "google-chrome"), "#!/bin/sh\nexit 0\n")
		writeFakeExecutable(t, filepath.Join(pwDir, "chromium-1248", "chrome-linux64", "chrome"), "#!/bin/sh\nexit 0\n")

		got, err := chrome.DiscoverBinaryIn(chrome.DiscoveryOptions{
			PathEnv:        binDir,
			PlaywrightDirs: []string{pwDir},
		})
		if err != nil {
			t.Fatalf("DiscoverBinaryIn() error = %v", err)
		}
		if got != nativeChrome {
			t.Fatalf("DiscoverBinaryIn() = %q, want %q", got, nativeChrome)
		}
	})

	t.Run("prefers newest playwright revision over snap wrapper", func(t *testing.T) {
		root := t.TempDir()
		binDir := filepath.Join(root, "bin")
		pwDir := filepath.Join(root, "ms-playwright")
		writeFakeExecutable(t, filepath.Join(binDir, "chromium-browser"), "#!/bin/sh\nexec /snap/bin/chromium \"$@\"\n")
		writeFakeExecutable(t, filepath.Join(pwDir, "chromium-1200", "chrome-linux64", "chrome"), "#!/bin/sh\nexit 0\n")
		newestPW := writeFakeExecutable(t, filepath.Join(pwDir, "chromium-1248", "chrome-linux64", "chrome"), "#!/bin/sh\nexit 0\n")

		got, err := chrome.DiscoverBinaryIn(chrome.DiscoveryOptions{
			PathEnv:        binDir,
			PlaywrightDirs: []string{pwDir},
		})
		if err != nil {
			t.Fatalf("DiscoverBinaryIn() error = %v", err)
		}
		if got != newestPW {
			t.Fatalf("DiscoverBinaryIn() = %q, want %q", got, newestPW)
		}
	})

	t.Run("falls back to snap wrapper when no other binary exists", func(t *testing.T) {
		root := t.TempDir()
		binDir := filepath.Join(root, "bin")
		snapWrapper := writeFakeExecutable(t, filepath.Join(binDir, "chromium-browser"), "#!/bin/sh\nexec /snap/bin/chromium \"$@\"\n")

		got, err := chrome.DiscoverBinaryIn(chrome.DiscoveryOptions{
			PathEnv: binDir,
		})
		if err != nil {
			t.Fatalf("DiscoverBinaryIn() error = %v", err)
		}
		if got != snapWrapper {
			t.Fatalf("DiscoverBinaryIn() = %q, want %q", got, snapWrapper)
		}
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

func TestProcessManagedStartPersistentProfileAndAutoRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome supervision test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	profileDir := filepath.Join(t.TempDir(), "profile")
	proc := chrome.NewProcess(chrome.ProcessConfig{
		UserDataDir:  profileDir,
		RestartDelay: 50 * time.Millisecond,
	})
	t.Cleanup(func() { _ = proc.Close() })

	if err := proc.Start(ctx); err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	firstPID := proc.PID()
	if firstPID <= 0 {
		t.Fatalf("initial PID = %d, want > 0", firstPID)
	}
	if !strings.HasPrefix(proc.BrowserWSURL(), "ws://") {
		t.Fatalf("BrowserWSURL() = %q, want ws:// URL", proc.BrowserWSURL())
	}
	assertCDPVersionOK(t, ctx, proc.CDPAddr())

	entries, err := os.ReadDir(profileDir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("expected persistent profile data in %s, entries=%d err=%v", profileDir, len(entries), err)
	}

	changed := proc.Changed()
	if err := syscall.Kill(firstPID, syscall.SIGKILL); err != nil {
		t.Fatalf("Kill(%d) error = %v", firstPID, err)
	}

	select {
	case <-changed:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for managed Chrome to restart: %v", ctx.Err())
	}

	restartedPID := proc.PID()
	if restartedPID <= 0 || restartedPID == firstPID {
		t.Fatalf("restarted PID = %d, want new PID != %d", restartedPID, firstPID)
	}
	assertCDPVersionOK(t, ctx, proc.CDPAddr())

	if err := proc.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	waitForProcessGone(t, restartedPID)
}

func TestProcessExternalCDPURLDoesNotKillExternalBrowser(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome attach test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	external := chrome.NewProcess(chrome.ProcessConfig{
		UserDataDir: filepath.Join(t.TempDir(), "external-profile"),
	})
	t.Cleanup(func() { _ = external.Close() })

	if err := external.Start(ctx); err != nil {
		t.Fatalf("external.Start() error = %v", err)
	}
	externalPID := external.PID()

	attached := chrome.NewProcess(chrome.ProcessConfig{
		ExternalCDPURL: "http://" + external.CDPAddr(),
	})
	if err := attached.Start(ctx); err != nil {
		t.Fatalf("attached.Start() error = %v", err)
	}
	if attached.PID() != 0 {
		t.Fatalf("attached.PID() = %d, want 0 in external mode", attached.PID())
	}
	if attached.BrowserWSURL() != external.BrowserWSURL() {
		t.Fatalf("attached BrowserWSURL = %q, want %q", attached.BrowserWSURL(), external.BrowserWSURL())
	}

	if err := attached.Close(); err != nil {
		t.Fatalf("attached.Close() error = %v", err)
	}

	if err := syscall.Kill(externalPID, 0); err != nil {
		t.Fatalf("external browser pid %d was killed on attached.Close(): %v", externalPID, err)
	}
	assertCDPVersionOK(t, ctx, external.CDPAddr())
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

func assertCDPVersionOK(t *testing.T, ctx context.Context, cdpAddr string) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+cdpAddr+"/json/version", nil)
	if err != nil {
		t.Fatalf("NewRequest error = %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /json/version on %s error = %v", cdpAddr, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /json/version status = %d, want 200", resp.StatusCode)
	}
}

func waitForProcessGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("process %d still alive after Close()", pid)
}
