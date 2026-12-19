package media_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lw396/termcast-browser/internal/media"
)

func TestDiscoverFFmpegInPriority(t *testing.T) {
	t.Run("prefers PATH ffmpeg over playwright cache", func(t *testing.T) {
		root := t.TempDir()
		binDir := filepath.Join(root, "bin")
		pwDir := filepath.Join(root, "ms-playwright")
		pathFFmpeg := writeFakeBin(t, filepath.Join(binDir, "ffmpeg"))
		writeFakeBin(t, filepath.Join(pwDir, "ffmpeg-1013", "ffmpeg-linux"))

		got, err := media.DiscoverFFmpegIn(media.FFmpegDiscoveryOptions{
			PathEnv:        binDir,
			PlaywrightDirs: []string{pwDir},
		})
		if err != nil {
			t.Fatalf("DiscoverFFmpegIn() error = %v", err)
		}
		if got != pathFFmpeg {
			t.Fatalf("DiscoverFFmpegIn() = %q, want %q", got, pathFFmpeg)
		}
	})

	t.Run("falls back to newest playwright ffmpeg revision", func(t *testing.T) {
		root := t.TempDir()
		pwDir := filepath.Join(root, "ms-playwright")
		writeFakeBin(t, filepath.Join(pwDir, "ffmpeg-1011", "ffmpeg-linux"))
		newest := writeFakeBin(t, filepath.Join(pwDir, "ffmpeg-1013", "ffmpeg-linux"))

		got, err := media.DiscoverFFmpegIn(media.FFmpegDiscoveryOptions{
			PathEnv:        t.TempDir(),
			PlaywrightDirs: []string{pwDir},
		})
		if err != nil {
			t.Fatalf("DiscoverFFmpegIn() error = %v", err)
		}
		if got != newest {
			t.Fatalf("DiscoverFFmpegIn() = %q, want %q", got, newest)
		}
	})

	t.Run("returns error when ffmpeg is unavailable", func(t *testing.T) {
		_, err := media.DiscoverFFmpegIn(media.FFmpegDiscoveryOptions{
			PathEnv:        t.TempDir(),
			PlaywrightDirs: []string{t.TempDir()},
		})
		if err == nil {
			t.Fatal("DiscoverFFmpegIn() error = nil, want error")
		}
	})
}

func writeFakeBin(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll(%s) error = %v", path, err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("WriteFile(%s) error = %v", path, err)
	}
	return path
}
