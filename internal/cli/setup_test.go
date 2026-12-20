package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lw396/termcast-browser/internal/setup"
)

func TestCLISetupFFmpegAndNoAutoInstall(t *testing.T) {
	payload := []byte("#!/bin/sh\necho fake-ffmpeg\n")
	sumBytes := sha256.Sum256(payload)
	sum := hex.EncodeToString(sumBytes[:])

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/checksums.txt":
			_, _ = fmt.Fprintf(w, "%s  ffmpeg-linux-x64\n%s  ffmpeg-linux-arm64\n%s  ffmpeg-osx-x64\n%s  ffmpeg-osx-arm64\n", sum, sum, sum, sum)
		case "/ffmpeg-linux-x64", "/ffmpeg-linux-arm64", "/ffmpeg-osx-x64", "/ffmpeg-osx-arm64":
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("PATH", filepath.Join(root, "empty-bin"))
	t.Setenv("PLAYWRIGHT_BROWSERS_PATH", filepath.Join(root, "empty-pw"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg-data"))
	t.Setenv(setup.EnvFFmpegBaseURL, srv.URL)

	var stdout, stderr bytes.Buffer
	streams := appIO{stdout: &stdout, stderr: &stderr}
	err := runWithIO(t.Context(), []string{"termcast-browser", "setup", "--ffmpeg", "--no-auto-install"}, streams)
	if !errors.Is(err, setup.ErrAutoInstallDisabled) {
		t.Fatalf("setup --ffmpeg --no-auto-install error = %v, want ErrAutoInstallDisabled", err)
	}

	stdout.Reset()
	stderr.Reset()
	err = runWithIO(t.Context(), []string{"termcast-browser", "setup", "--ffmpeg"}, streams)
	if err != nil {
		t.Fatalf("setup --ffmpeg error = %v (stderr=%s)", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "FFmpeg:") || !strings.Contains(stdout.String(), "installed") {
		t.Fatalf("setup stdout = %q, want FFmpeg installed summary", stdout.String())
	}
	if !strings.Contains(stderr.String(), "100%") {
		t.Fatalf("setup stderr = %q, want progress output", stderr.String())
	}
}

func TestCLISetupPluginAutoDetectDryRunAndUninstall(t *testing.T) {
	root := t.TempDir()
	xdgConfig := filepath.Join(root, "xdg-config")
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}
	for _, name := range []string{"rex", "herdr"} {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatalf("write fake %s: %v", name, err)
		}
	}

	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("XDG_CONFIG_HOME", xdgConfig)
	t.Setenv("REX_CONFIG", "")
	t.Setenv("HERDR_CONFIG_PATH", "")
	t.Setenv("TERM_PROGRAM", "")
	t.Setenv("HERDR_ENV", "")
	t.Setenv("PATH", binDir)

	// Dry-run previews both detected plugins without writing.
	var stdout, stderr bytes.Buffer
	streams := appIO{stdout: &stdout, stderr: &stderr}
	if err := runWithIO(t.Context(), []string{"termcast-browser", "setup", "--plugin", "all", "--dry-run"}, streams); err != nil {
		t.Fatalf("setup --plugin all --dry-run error = %v", err)
	}
	if !strings.Contains(stdout.String(), "rex") || !strings.Contains(stdout.String(), "herdr") {
		t.Fatalf("dry-run stdout = %q, want rex and herdr preview", stdout.String())
	}
	if _, err := os.Stat(filepath.Join(xdgConfig, "rex", "init.lua")); !os.IsNotExist(err) {
		t.Fatal("dry-run unexpectedly created rex init.lua")
	}

	// Real install configures both detected plugins.
	stdout.Reset()
	if err := runWithIO(t.Context(), []string{"termcast-browser", "setup", "--plugin", "all"}, streams); err != nil {
		t.Fatalf("setup --plugin all error = %v", err)
	}
	if !strings.Contains(stdout.String(), "Plugin (rex):") || !strings.Contains(stdout.String(), "Plugin (herdr):") {
		t.Fatalf("setup stdout = %q", stdout.String())
	}

	// Uninstall removes both cleanly.
	stdout.Reset()
	if err := runWithIO(t.Context(), []string{"termcast-browser", "setup", "--plugin", "all", "--uninstall"}, streams); err != nil {
		t.Fatalf("setup --uninstall error = %v", err)
	}
	if !strings.Contains(stdout.String(), "uninstalled") {
		t.Fatalf("uninstall stdout = %q, want uninstalled summary", stdout.String())
	}
	if _, err := os.Stat(filepath.Join(xdgConfig, "herdr", "config.toml")); !os.IsNotExist(err) {
		t.Fatal("herdr config.toml still exists after uninstalling generated-only config")
	}
}
