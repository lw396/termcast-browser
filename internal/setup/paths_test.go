package setup_test

import (
	"path/filepath"
	"testing"

	"github.com/lw396/termcast-browser/internal/setup"
)

func TestManagedDirsRespectXDGAndHome(t *testing.T) {
	xdg := filepath.Join(t.TempDir(), "xdg-data")
	t.Setenv("XDG_DATA_HOME", xdg)

	if got, want := setup.DataDir(), filepath.Join(xdg, "termcast-browser"); got != want {
		t.Fatalf("DataDir() = %q, want %q", got, want)
	}
	if got, want := setup.BrowsersDir(), filepath.Join(xdg, "termcast-browser", "browsers"); got != want {
		t.Fatalf("BrowsersDir() = %q, want %q", got, want)
	}
	if got, want := setup.FFmpegDir(), filepath.Join(xdg, "termcast-browser", "ffmpeg"); got != want {
		t.Fatalf("FFmpegDir() = %q, want %q", got, want)
	}

	home := filepath.Join(t.TempDir(), "home")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("HOME", home)
	if got, want := setup.BrowsersDir(), filepath.Join(home, ".local", "share", "termcast-browser", "browsers"); got != want {
		t.Fatalf("BrowsersDir() fallback = %q, want %q", got, want)
	}
	if got, want := setup.BinDir(), filepath.Join(home, ".local", "bin"); got != want {
		t.Fatalf("BinDir() = %q, want %q", got, want)
	}
}

func TestBaseURLOverrides(t *testing.T) {
	t.Setenv(setup.EnvChromeBaseURL, "http://127.0.0.1:9991/cft/")
	t.Setenv(setup.EnvFFmpegBaseURL, "http://127.0.0.1:9992/ffmpeg/")

	if got := setup.ChromeBaseURL(); got != "http://127.0.0.1:9991/cft" {
		t.Fatalf("ChromeBaseURL() = %q, want trimmed override", got)
	}
	if got := setup.FFmpegBaseURL(); got != "http://127.0.0.1:9992/ffmpeg" {
		t.Fatalf("FFmpegBaseURL() = %q, want trimmed override", got)
	}

	t.Setenv(setup.EnvChromeBaseURL, "")
	t.Setenv(setup.EnvFFmpegBaseURL, "")
	if got := setup.ChromeBaseURL(); got != setup.DefaultChromeBaseURL {
		t.Fatalf("default ChromeBaseURL() = %q, want %q", got, setup.DefaultChromeBaseURL)
	}
	if got := setup.FFmpegBaseURL(); got != setup.DefaultFFmpegBaseURL {
		t.Fatalf("default FFmpegBaseURL() = %q, want %q", got, setup.DefaultFFmpegBaseURL)
	}
}

func TestPlatformMappings(t *testing.T) {
	chromeCases := []struct {
		goos, goarch, want string
	}{
		{"linux", "amd64", "linux64"},
		{"linux", "arm64", "linux-arm64"},
		{"darwin", "amd64", "mac-x64"},
		{"darwin", "arm64", "mac-arm64"},
	}
	for _, tc := range chromeCases {
		got, err := setup.ChromePlatform(tc.goos, tc.goarch)
		if err != nil || got != tc.want {
			t.Fatalf("ChromePlatform(%s, %s) = (%q, %v), want %q", tc.goos, tc.goarch, got, err, tc.want)
		}
	}
	if _, err := setup.ChromePlatform("windows", "amd64"); err == nil {
		t.Fatal("ChromePlatform(windows, amd64) error = nil, want error")
	}

	ffmpegCases := []struct {
		goos, goarch, want string
	}{
		{"linux", "amd64", "ffmpeg-linux-x64"},
		{"linux", "arm64", "ffmpeg-linux-arm64"},
		{"darwin", "amd64", "ffmpeg-osx-x64"},
		{"darwin", "arm64", "ffmpeg-osx-arm64"},
	}
	for _, tc := range ffmpegCases {
		got, err := setup.FFmpegAssetName(tc.goos, tc.goarch)
		if err != nil || got != tc.want {
			t.Fatalf("FFmpegAssetName(%s, %s) = (%q, %v), want %q", tc.goos, tc.goarch, got, err, tc.want)
		}
	}
	if _, err := setup.FFmpegAssetName("windows", "amd64"); err == nil {
		t.Fatal("FFmpegAssetName(windows, amd64) error = nil, want error")
	}
}
