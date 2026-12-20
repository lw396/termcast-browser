package setup_test

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/setup"
)

func TestEnsureDependenciesNumberedStepsAndReuse(t *testing.T) {
	archive := buildTestZip(t, map[string]string{
		"chrome-linux64/chrome": "#!/bin/sh\nexit 0\n",
	})
	archiveSum := sha256Hex(archive)
	ffmpegPayload := []byte("#!/bin/sh\nexit 0\n")
	ffmpegSum := sha256Hex(ffmpegPayload)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cft/last-known-good-versions-with-downloads.json":
			_, _ = fmt.Fprintf(w, `{"channels":{"Stable":{"version":"131.0.6778.204","downloads":{"chrome":[{"platform":"linux64","url":"%s/cft/chrome.zip","sha256":"%s"}]}}}}`, srv.URL, archiveSum)
		case "/cft/chrome.zip":
			_, _ = w.Write(archive)
		case "/ffmpeg/checksums.txt":
			_, _ = fmt.Fprintf(w, "%s  ffmpeg-linux-x64\n", ffmpegSum)
		case "/ffmpeg/ffmpeg-linux-x64":
			_, _ = w.Write(ffmpegPayload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	root := t.TempDir()
	browsersDir := filepath.Join(root, "browsers")
	ffmpegDir := filepath.Join(root, "ffmpeg")
	emptyPath := filepath.Join(root, "empty-bin")

	var progress bytes.Buffer
	opts := setup.EnsureOptions{
		NeedBrowser:   true,
		NeedFFmpeg:    true,
		ChromeBaseURL: srv.URL + "/cft",
		FFmpegBaseURL: srv.URL + "/ffmpeg",
		BrowsersDir:   browsersDir,
		FFmpegDir:     ffmpegDir,
		GOOS:          "linux",
		GOARCH:        "amd64",
		Progress:      &progress,
		Client:        srv.Client(),
		ChromeDiscover: &chrome.DiscoveryOptions{
			PathEnv:     emptyPath,
			ManagedDirs: []string{browsersDir},
		},
		FFmpegDiscover: &media.FFmpegDiscoveryOptions{
			PathEnv:     emptyPath,
			ManagedDirs: []string{ffmpegDir},
		},
	}

	res, err := setup.EnsureDependencies(t.Context(), opts)
	if err != nil {
		t.Fatalf("EnsureDependencies() error = %v", err)
	}
	if !res.BrowserDownloaded || !res.FFmpegDownloaded {
		t.Fatalf("EnsureDependencies() = %+v, want both downloaded", res)
	}
	out := progress.String()
	if !strings.Contains(out, "[1/2]") || !strings.Contains(out, "[2/2]") {
		t.Fatalf("progress = %q, want [1/2] and [2/2] step labels", out)
	}

	progress.Reset()
	res2, err := setup.EnsureDependencies(t.Context(), opts)
	if err != nil {
		t.Fatalf("second EnsureDependencies() error = %v", err)
	}
	if res2.BrowserDownloaded || res2.FFmpegDownloaded {
		t.Fatalf("second EnsureDependencies() = %+v, want reuse without redownload", res2)
	}
	if progress.Len() != 0 {
		t.Fatalf("expected silent stderr on reuse, got %q", progress.String())
	}
}
