package paths_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lw396/termcast-browser/internal/paths"
)

func TestDataDirsRespectXDGAndHome(t *testing.T) {
	xdg := filepath.Join(t.TempDir(), "xdg-data")
	t.Setenv("XDG_DATA_HOME", xdg)

	if got, want := paths.DataDir(), filepath.Join(xdg, "termcast-browser"); got != want {
		t.Fatalf("DataDir() = %q, want %q", got, want)
	}
	if got, want := paths.BrowsersDir(), filepath.Join(xdg, "termcast-browser", "browsers"); got != want {
		t.Fatalf("BrowsersDir() = %q, want %q", got, want)
	}
	if got, want := paths.FFmpegDir(), filepath.Join(xdg, "termcast-browser", "ffmpeg"); got != want {
		t.Fatalf("FFmpegDir() = %q, want %q", got, want)
	}
	if got, want := paths.ProfileDir(), filepath.Join(xdg, "termcast-browser", "profile"); got != want {
		t.Fatalf("ProfileDir() = %q, want %q", got, want)
	}

	home := filepath.Join(t.TempDir(), "home")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("HOME", home)
	if got, want := paths.BrowsersDir(), filepath.Join(home, ".local", "share", "termcast-browser", "browsers"); got != want {
		t.Fatalf("BrowsersDir() fallback = %q, want %q", got, want)
	}
}

func TestConfigDirAndSocketPath(t *testing.T) {
	xdgCfg := filepath.Join(t.TempDir(), "xdg-config")
	t.Setenv("XDG_CONFIG_HOME", xdgCfg)
	if got := paths.ConfigDir(); got != xdgCfg {
		t.Fatalf("ConfigDir() = %q, want %q", got, xdgCfg)
	}
	if got, want := paths.AppConfigDir(), filepath.Join(xdgCfg, "termcast-browser"); got != want {
		t.Fatalf("AppConfigDir() = %q, want %q", got, want)
	}
	if got, want := paths.ConfigFilePath(), filepath.Join(xdgCfg, "termcast-browser", "config.json"); got != want {
		t.Fatalf("ConfigFilePath() = %q, want %q", got, want)
	}

	home := filepath.Join(t.TempDir(), "home")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", home)
	if got, want := paths.ConfigDir(), filepath.Join(home, ".config"); got != want {
		t.Fatalf("ConfigDir() fallback = %q, want %q", got, want)
	}
	if got, want := paths.AppConfigDir(), filepath.Join(home, ".config", "termcast-browser"); got != want {
		t.Fatalf("AppConfigDir() fallback = %q, want %q", got, want)
	}
	if got, want := paths.ConfigFilePath(), filepath.Join(home, ".config", "termcast-browser", "config.json"); got != want {
		t.Fatalf("ConfigFilePath() fallback = %q, want %q", got, want)
	}

	runtimeDir := filepath.Join(t.TempDir(), "run")
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	if got, want := paths.SocketPath(), filepath.Join(runtimeDir, "termcast-browser.sock"); got != want {
		t.Fatalf("SocketPath() = %q, want %q", got, want)
	}

	t.Setenv("XDG_RUNTIME_DIR", "")
	wantSock := filepath.Join("/tmp", fmt.Sprintf("termcast-browser-%d.sock", os.Getuid()))
	if got := paths.SocketPath(); got != wantSock {
		t.Fatalf("SocketPath() fallback = %q, want %q", got, wantSock)
	}
}
