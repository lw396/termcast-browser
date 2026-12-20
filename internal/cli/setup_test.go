package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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
