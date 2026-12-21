package media_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lw396/termcast-browser/internal/media"
)

func TestCodecNegotiationAndPreferences(t *testing.T) {
	if !media.IsSupportedCodec(media.CodecRaw) || !media.IsSupportedCodec(media.CodecH264) || !media.IsSupportedCodec(media.CodecVP8) || media.IsSupportedCodec(media.CodecPNG) || media.IsSupportedCodec(media.CodecTile) || media.IsSupportedCodec("av1") {
		t.Fatal("unexpected IsSupportedCodec results")
	}
	if !media.CodecH264.IsInterFrame() || !media.CodecVP8.IsInterFrame() || media.CodecRaw.IsInterFrame() || media.CodecPNG.IsInterFrame() || media.CodecTile.IsInterFrame() {
		t.Fatal("unexpected IsInterFrame results")
	}
	if got := media.PreferredCodecs(media.CodecRaw); !slices.Equal(got, []string{"raw", "h264", "vp8"}) {
		t.Fatalf("PreferredCodecs(raw) = %v, want [raw h264 vp8]", got)
	}
	if got := media.PreferredCodecs(media.CodecVP8); !slices.Equal(got, []string{"vp8", "h264"}) {
		t.Fatalf("PreferredCodecs(vp8) = %v, want [vp8 h264]", got)
	}
	if got := media.PreferredCodecs(""); !slices.Equal(got, []string{"h264", "vp8"}) {
		t.Fatalf("PreferredCodecs(\"\") = %v, want [h264 vp8]", got)
	}
	if got := media.NegotiateCodec([]string{"raw", "h264", "vp8"}, media.CodecH264); got != media.CodecRaw {
		t.Fatalf("NegotiateCodec([raw h264 vp8], h264) = %q, want raw", got)
	}
	if got := media.NegotiateCodec([]string{"av1", "vp8"}, media.CodecH264); got != media.CodecVP8 {
		t.Fatalf("NegotiateCodec([av1 vp8], h264) = %q, want vp8", got)
	}
	if got := media.NegotiateCodec([]string{"av1"}, media.CodecVP8); got != media.CodecVP8 {
		t.Fatalf("NegotiateCodec([av1], vp8) = %q, want vp8 fallback", got)
	}
	if got := media.NegotiateCodec(nil, "invalid"); got != media.DefaultCodec {
		t.Fatalf("NegotiateCodec(nil, invalid) = %q, want %q", got, media.DefaultCodec)
	}
}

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

	t.Run("falls back to managed user-space ffmpeg", func(t *testing.T) {
		managedDir := filepath.Join(t.TempDir(), "ffmpeg")
		want := writeFakeBin(t, filepath.Join(managedDir, "ffmpeg"))

		match, err := media.DiscoverFFmpegDetailedIn(media.FFmpegDiscoveryOptions{
			PathEnv:        t.TempDir(),
			PlaywrightDirs: []string{t.TempDir()},
			ManagedDirs:    []string{managedDir},
		})
		if err != nil {
			t.Fatalf("DiscoverFFmpegDetailedIn() error = %v", err)
		}
		if match.Path != want || match.Source != media.FFmpegSourceManaged {
			t.Fatalf("DiscoverFFmpegDetailedIn() = %+v, want path=%q source=%q", match, want, media.FFmpegSourceManaged)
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
