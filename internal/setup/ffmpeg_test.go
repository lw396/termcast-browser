package setup_test

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/setup"
)

func TestEnsureFFmpegReusesExistingWithoutNetwork(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
	}))
	defer srv.Close()

	binDir := filepath.Join(t.TempDir(), "bin")
	existing := filepath.Join(binDir, "ffmpeg")
	writeTestExec(t, existing, "#!/bin/sh\nexit 0\n")

	got, err := setup.EnsureFFmpeg(t.Context(), setup.FFmpegOptions{
		BaseURL:   srv.URL,
		FFmpegDir: filepath.Join(t.TempDir(), "ffmpeg"),
		Client:    srv.Client(),
		DiscoverOpts: &media.FFmpegDiscoveryOptions{
			PathEnv: binDir,
		},
	})
	if err != nil {
		t.Fatalf("EnsureFFmpeg() error = %v", err)
	}
	if got != existing {
		t.Fatalf("EnsureFFmpeg() = %q, want %q", got, existing)
	}
	if hits.Load() != 0 {
		t.Fatalf("unexpected HTTP hits = %d, want 0", hits.Load())
	}
}

func TestEnsureFFmpegRespectsNoAutoInstall(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
	}))
	defer srv.Close()

	_, err := setup.EnsureFFmpeg(t.Context(), setup.FFmpegOptions{
		BaseURL:       srv.URL,
		FFmpegDir:     filepath.Join(t.TempDir(), "ffmpeg"),
		NoAutoInstall: true,
		Client:        srv.Client(),
		DiscoverOpts: &media.FFmpegDiscoveryOptions{
			PathEnv: t.TempDir(),
		},
	})
	if !errors.Is(err, setup.ErrAutoInstallDisabled) {
		t.Fatalf("EnsureFFmpeg(NoAutoInstall) error = %v, want ErrAutoInstallDisabled", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("unexpected HTTP hits = %d, want 0", hits.Load())
	}
}

func TestEnsureFFmpegDownloadsVerifiesAndInstalls(t *testing.T) {
	payload := []byte("#!/bin/sh\necho fake-ffmpeg\n")
	sum := sha256Hex(payload)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/checksums.txt":
			_, _ = fmt.Fprintf(w, "%s  ffmpeg-linux-x64\n", sum)
		case "/ffmpeg-linux-x64":
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ffmpegDir := filepath.Join(t.TempDir(), "ffmpeg")
	var progress bytes.Buffer
	got, err := setup.EnsureFFmpeg(t.Context(), setup.FFmpegOptions{
		BaseURL:   srv.URL,
		FFmpegDir: ffmpegDir,
		GOOS:      "linux",
		GOARCH:    "amd64",
		Step:      "2/2",
		Progress:  &progress,
		Client:    srv.Client(),
		DiscoverOpts: &media.FFmpegDiscoveryOptions{
			PathEnv:     t.TempDir(),
			ManagedDirs: []string{ffmpegDir},
		},
	})
	if err != nil {
		t.Fatalf("EnsureFFmpeg() error = %v", err)
	}

	want := filepath.Join(ffmpegDir, "ffmpeg")
	if got != want {
		t.Fatalf("EnsureFFmpeg() = %q, want %q", got, want)
	}
	info, err := os.Stat(want)
	if err != nil {
		t.Fatalf("Stat(%s) error = %v", want, err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("installed ffmpeg mode = %o, want 0755", info.Mode().Perm())
	}

	discovered, err := media.DiscoverFFmpegIn(media.FFmpegDiscoveryOptions{
		PathEnv:     t.TempDir(),
		ManagedDirs: []string{ffmpegDir},
	})
	if err != nil || discovered != want {
		t.Fatalf("DiscoverFFmpegIn() = (%q, %v), want %q", discovered, err, want)
	}

	if !strings.Contains(progress.String(), "static ffmpeg") || !strings.Contains(progress.String(), "100%") {
		t.Fatalf("progress output = %q, want static ffmpeg and 100%%", progress.String())
	}
	assertNoTempEntries(t, ffmpegDir)
}

func TestEnsureFFmpegRejectsSHA256Mismatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/checksums.txt":
			_, _ = fmt.Fprintf(w, "%s  ffmpeg-linux-x64\n", strings.Repeat("e", 64))
		case "/ffmpeg-linux-x64":
			_, _ = w.Write([]byte("tampered-ffmpeg"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ffmpegDir := filepath.Join(t.TempDir(), "ffmpeg")
	_, err := setup.EnsureFFmpeg(t.Context(), setup.FFmpegOptions{
		BaseURL:   srv.URL,
		FFmpegDir: ffmpegDir,
		GOOS:      "linux",
		GOARCH:    "amd64",
		Client:    srv.Client(),
		DiscoverOpts: &media.FFmpegDiscoveryOptions{
			PathEnv:     t.TempDir(),
			ManagedDirs: []string{ffmpegDir},
		},
	})
	if !errors.Is(err, setup.ErrChecksumMismatch) {
		t.Fatalf("EnsureFFmpeg(bad sha256) error = %v, want ErrChecksumMismatch", err)
	}
	assertDirEmpty(t, ffmpegDir)
}
