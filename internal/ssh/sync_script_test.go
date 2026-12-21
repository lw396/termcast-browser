package ssh

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestParseVersionOutput(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "release with commit and date",
			raw:  "termcast-browser version v0.2.0 (commit abc1234, built 2026-01-02T03:04:05Z)\n",
			want: "v0.2.0",
		},
		{
			name: "release tag only",
			raw:  "termcast-browser version v1.2.3\n",
			want: "v1.2.3",
		},
		{
			name: "dev build",
			raw:  "termcast-browser version dev\n",
			want: "dev",
		},
		{
			name: "bare version string",
			raw:  "v0.9.1\n",
			want: "v0.9.1",
		},
		{
			name: "phase 1 unknown flag error",
			raw:  "flag provided but not defined: -version\n",
			want: "",
		},
		{
			name: "empty output",
			raw:  "   \n",
			want: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ParseVersionOutput(tc.raw); got != tc.want {
				t.Fatalf("ParseVersionOutput(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestNormalizePlatformAndAssetName(t *testing.T) {
	tests := []struct {
		rawOS   string
		rawArch string
		want    string
		wantErr bool
	}{
		{rawOS: "Linux", rawArch: "x86_64", want: "termcast-browser-linux-amd64"},
		{rawOS: "Linux", rawArch: "aarch64", want: "termcast-browser-linux-arm64"},
		{rawOS: "Darwin", rawArch: "arm64", want: "termcast-browser-darwin-arm64"},
		{rawOS: "Darwin", rawArch: "x86_64", want: "termcast-browser-darwin-amd64"},
		{rawOS: "FreeBSD", rawArch: "amd64", wantErr: true},
		{rawOS: "Linux", rawArch: "riscv64", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.rawOS+"/"+tc.rawArch, func(t *testing.T) {
			plat, err := NormalizePlatform(tc.rawOS, tc.rawArch)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("NormalizePlatform(%q, %q) error = nil, want error", tc.rawOS, tc.rawArch)
				}
				return
			}
			if err != nil {
				t.Fatalf("NormalizePlatform(%q, %q) error = %v", tc.rawOS, tc.rawArch, err)
			}
			asset, err := ReleaseAssetName(plat.OS, plat.Arch)
			if err != nil {
				t.Fatalf("ReleaseAssetName(%q, %q) error = %v", plat.OS, plat.Arch, err)
			}
			if asset != tc.want {
				t.Fatalf("ReleaseAssetName = %q, want %q", asset, tc.want)
			}
		})
	}
}

func TestResolveReleaseDownloadURL(t *testing.T) {
	t.Run("default github releases url", func(t *testing.T) {
		t.Setenv(EnvReleaseBaseURL, "")
		t.Setenv(EnvBaseURL, "")
		got := ResolveReleaseDownloadURL("", "v0.2.0")
		want := "https://github.com/lw396/termcast-browser/releases/download/v0.2.0"
		if got != want {
			t.Fatalf("ResolveReleaseDownloadURL = %q, want %q", got, want)
		}
	})

	t.Run("TERMCAST_RELEASE_BASE_URL appends tag", func(t *testing.T) {
		t.Setenv(EnvReleaseBaseURL, "http://127.0.0.1:9999/releases/download/")
		t.Setenv(EnvBaseURL, "http://127.0.0.1:8888/ignored")
		got := ResolveReleaseDownloadURL("", "v0.3.0")
		want := "http://127.0.0.1:9999/releases/download/v0.3.0"
		if got != want {
			t.Fatalf("ResolveReleaseDownloadURL = %q, want %q", got, want)
		}
	})

	t.Run("TERMCAST_BASE_URL direct override matches install.sh", func(t *testing.T) {
		t.Setenv(EnvReleaseBaseURL, "")
		t.Setenv(EnvBaseURL, "http://127.0.0.1:8888/flat/")
		got := ResolveReleaseDownloadURL("", "v0.3.0")
		want := "http://127.0.0.1:8888/flat"
		if got != want {
			t.Fatalf("ResolveReleaseDownloadURL = %q, want %q", got, want)
		}
	})

	t.Run("explicit override takes precedence over env", func(t *testing.T) {
		t.Setenv(EnvReleaseBaseURL, "http://127.0.0.1:9999/env")
		got := ResolveReleaseDownloadURL("http://127.0.0.1:7777/direct/", "v0.4.0")
		want := "http://127.0.0.1:7777/direct/v0.4.0"
		if got != want {
			t.Fatalf("ResolveReleaseDownloadURL = %q, want %q", got, want)
		}
	})
}

func TestProbeRemoteIgnoresMOTDAndParsesMetadata(t *testing.T) {
	remoteHome := t.TempDir()
	binDir := filepath.Join(remoteHome, ".local", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir remote bin: %v", err)
	}
	remoteBin := filepath.Join(binDir, "termcast-browser")
	if err := os.WriteFile(remoteBin, []byte("#!/bin/sh\necho 'termcast-browser version v0.1.0 (commit deadbeef)'\n"), 0o755); err != nil {
		t.Fatalf("write fake remote binary: %v", err)
	}

	shimPath := filepath.Join(t.TempDir(), "ssh-motd-shim.sh")
	shim := fmt.Sprintf(`#!/bin/sh
echo "Welcome to Ubuntu 24.04 LTS"
echo "Last login: Mon Jan 1 00:00:00 2026"
export HOME=%q
export PATH="/usr/bin:/bin"
exec /bin/sh -s
`, remoteHome)
	if err := os.WriteFile(shimPath, []byte(shim), 0o755); err != nil {
		t.Fatalf("write ssh shim: %v", err)
	}

	got, err := ProbeRemote(t.Context(), SyncConfig{
		Host:   "devbox",
		SSHBin: shimPath,
	})
	if err != nil {
		t.Fatalf("ProbeRemote() error = %v", err)
	}
	if !got.Exists || got.BinaryPath != remoteBin || !got.Writable || got.InPath {
		t.Fatalf("unexpected probe flags/path: %+v", got)
	}
	if got.Version != "v0.1.0" || got.OS == "" || got.Arch == "" {
		t.Fatalf("unexpected probe metadata: %+v", got)
	}
}
