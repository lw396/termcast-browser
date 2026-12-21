package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIAttachLocalModeAndNoArgsUseLocalDaemon(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "zero args", args: []string{"termcast-browser", "--no-auto-install"}},
		{name: "attach without host", args: []string{"termcast-browser", "attach", "--no-auto-install"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("XDG_RUNTIME_DIR", filepath.Join(root, "run"))
			t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
			t.Setenv("HOME", filepath.Join(root, "home"))
			t.Setenv("PATH", filepath.Join(root, "empty-bin"))
			t.Setenv("PLAYWRIGHT_BROWSERS_PATH", filepath.Join(root, "empty-pw"))

			var stderr bytes.Buffer
			err := runWithIO(t.Context(), tc.args, appIO{stderr: &stderr})
			if err == nil {
				t.Fatalf("runWithIO(%v) error = nil, want local browser auto-install disabled error", tc.args)
			}
			if !strings.Contains(err.Error(), "no Chrome/Chromium") {
				t.Fatalf("runWithIO(%v) error = %q, want local browser check error", tc.args, err)
			}
		})
	}
}

func TestCLIAttachRejectsInvalidCodec(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	err := Run(t.Context(), []string{"termcast-browser", "attach", "--codec", "invalid"})
	if err == nil {
		t.Fatal("cli attach --codec invalid error = nil, want error")
	}
	if !strings.Contains(err.Error(), "unsupported codec") {
		t.Fatalf("cli attach --codec invalid error = %q, want unsupported codec", err.Error())
	}
}

func TestCLIAttachRemoteFlagsAcceptAutoUpgradeAndRemoteVersion(t *testing.T) {
	remoteHome := t.TempDir()
	shimPath := filepath.Join(t.TempDir(), "ssh-shim.sh")
	script := fmt.Sprintf(`#!/bin/sh
while [ "$#" -gt 0 ]; do
  if [ "$1" = "--" ]; then shift; break; fi
  shift
done
shift
export HOME=%q
export PATH="/usr/bin:/bin"
exec /bin/sh -c "exec $*"
`, remoteHome)
	if err := os.WriteFile(shimPath, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile(ssh-shim) error = %v", err)
	}

	var stderr bytes.Buffer
	err := runWithIO(t.Context(), []string{
		"termcast-browser", "attach",
		"--ssh-bin", shimPath,
		"--no-auto-install",
		"--auto-upgrade",
		"--remote-version", "v0.2.0",
		"devbox",
	}, appIO{stderr: &stderr})
	if err == nil {
		t.Fatal("cli attach with missing remote binary and --no-auto-install error = nil, want error")
	}
	if !strings.Contains(err.Error(), "--no-auto-install") {
		t.Fatalf("cli attach error = %q, want --no-auto-install", err.Error())
	}
}

func TestCLIAttachValidatesDPRFlag(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	for _, bad := range []string{"0", "-1", "nope"} {
		err := Run(t.Context(), []string{"termcast-browser", "attach", "--dpr", bad})
		if err == nil {
			t.Fatalf("cli attach --dpr %q error = nil, want error", bad)
		}
		if !strings.Contains(err.Error(), "invalid dpr") {
			t.Fatalf("cli attach --dpr %q error = %q, want invalid dpr", bad, err.Error())
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, args := range [][]string{
		{"termcast-browser", "--dpr", "2"},
		{"termcast-browser", "attach", "--dpr", "auto"},
	} {
		if err := Run(ctx, args); err != nil {
			t.Fatalf("Run(%v) with canceled ctx error = %v, want nil", args, err)
		}
	}
}
