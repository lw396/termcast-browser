package setup_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/setup"
)

func TestDownloadFileAtomicVerifiedWithProgress(t *testing.T) {
	payload := bytes.Repeat([]byte("termcast-binary-chunk-"), 2048)
	sum := sha256Hex(payload)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	destDir := filepath.Join(t.TempDir(), "bin")
	destPath := filepath.Join(destDir, "tool")
	var progress bytes.Buffer

	gotSum, err := setup.DownloadFile(t.Context(), setup.DownloadRequest{
		URL:            srv.URL + "/tool",
		DestPath:       destPath,
		ExpectedSHA256: sum,
		Mode:           0o755,
		Step:           "1/2",
		Component:      "static ffmpeg",
		Progress:       &progress,
		Client:         srv.Client(),
	})
	if err != nil {
		t.Fatalf("DownloadFile() error = %v", err)
	}
	if gotSum != sum {
		t.Fatalf("DownloadFile() sha256 = %q, want %q", gotSum, sum)
	}

	gotBytes, err := os.ReadFile(destPath)
	if err != nil {
		t.Fatalf("ReadFile(destPath) error = %v", err)
	}
	if !bytes.Equal(gotBytes, payload) {
		t.Fatalf("downloaded payload mismatch: got %d bytes, want %d", len(gotBytes), len(payload))
	}
	info, err := os.Stat(destPath)
	if err != nil {
		t.Fatalf("Stat(destPath) error = %v", err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("destPath mode = %o, want 0755", info.Mode().Perm())
	}

	entries, err := os.ReadDir(destDir)
	if err != nil {
		t.Fatalf("ReadDir(destDir) error = %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "tool" {
		t.Fatalf("unexpected leftover files in destDir: %v", entryNames(entries))
	}

	out := progress.String()
	for _, want := range []string{"[1/2]", "static ffmpeg", "100%", "MB", "MB/s"} {
		if !strings.Contains(out, want) {
			t.Fatalf("progress output %q missing %q", out, want)
		}
	}
}

func TestDownloadFileRejectsSHA256MismatchAndCleansTempFile(t *testing.T) {
	payload := []byte("corrupted-payload")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	destDir := filepath.Join(t.TempDir(), "bin")
	destPath := filepath.Join(destDir, "tool")

	_, err := setup.DownloadFile(t.Context(), setup.DownloadRequest{
		URL:            srv.URL + "/tool",
		DestPath:       destPath,
		ExpectedSHA256: strings.Repeat("0", 64),
		Mode:           0o755,
		Client:         srv.Client(),
	})
	if !errors.Is(err, setup.ErrChecksumMismatch) {
		t.Fatalf("DownloadFile() error = %v, want ErrChecksumMismatch", err)
	}
	if _, statErr := os.Stat(destPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("destPath should not exist after mismatch, stat err = %v", statErr)
	}
	entries, err := os.ReadDir(destDir)
	if err != nil {
		t.Fatalf("ReadDir(destDir) error = %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("leftover temp files after mismatch: %v", entryNames(entries))
	}
}

func TestDownloadFileCancellationCleansPartialTempFile(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1048576")
		_, _ = w.Write(bytes.Repeat([]byte("a"), 8192))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		close(started)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()

	destDir := filepath.Join(t.TempDir(), "bin")
	destPath := filepath.Join(destDir, "tool")

	ctx, cancel := context.WithCancel(t.Context())
	errCh := make(chan error, 1)
	go func() {
		_, err := setup.DownloadFile(ctx, setup.DownloadRequest{
			URL:      srv.URL + "/slow",
			DestPath: destPath,
			Mode:     0o755,
			Client:   srv.Client(),
		})
		errCh <- err
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("download did not start in time")
	}
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("DownloadFile(canceled) error = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("DownloadFile did not abort promptly on cancellation")
	}

	entries, err := os.ReadDir(destDir)
	if err != nil {
		t.Fatalf("ReadDir(destDir) error = %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("leftover temp files after cancellation: %v", entryNames(entries))
	}
}

func TestParseChecksumFile(t *testing.T) {
	sumA := strings.Repeat("a", 64)
	sumB := strings.Repeat("b", 64)
	content := sumA + "  ffmpeg-linux-x64\n" + sumB + " *ffmpeg-linux-arm64\n"

	got, ok := setup.ParseChecksumFile(content, "ffmpeg-linux-x64")
	if !ok || got != sumA {
		t.Fatalf("ParseChecksumFile(x64) = (%q, %v), want (%q, true)", got, ok, sumA)
	}
	got, ok = setup.ParseChecksumFile(content, "ffmpeg-linux-arm64")
	if !ok || got != sumB {
		t.Fatalf("ParseChecksumFile(arm64) = (%q, %v), want (%q, true)", got, ok, sumB)
	}
	got, ok = setup.ParseChecksumFile(sumA+"\n", "any-file")
	if !ok || got != sumA {
		t.Fatalf("ParseChecksumFile(bare) = (%q, %v), want (%q, true)", got, ok, sumA)
	}
	if _, ok := setup.ParseChecksumFile(content, "missing"); ok {
		t.Fatal("ParseChecksumFile(missing) = true, want false")
	}
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func entryNames(entries []os.DirEntry) []string {
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}
