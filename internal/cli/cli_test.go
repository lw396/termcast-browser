package cli

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIConnectNoAutostart(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "missing.sock")
	err := Run(t.Context(), []string{"termcast-browser", "connect", "--no-autostart", "--socket", sockPath})
	if err == nil {
		t.Fatal("cli connect --no-autostart error = nil, want error")
	}
	if !strings.Contains(err.Error(), "autostart disabled") {
		t.Fatalf("cli connect --no-autostart error = %q, want autostart-disabled error", err.Error())
	}
}

func TestCLIRejectsUnknownRootArgument(t *testing.T) {
	err := Run(t.Context(), []string{"termcast-browser", "unknown-cmd"})
	if err == nil {
		t.Fatal("cli unknown-cmd error = nil, want error")
	}
	if !strings.Contains(err.Error(), "attach unknown-cmd") {
		t.Fatalf("cli unknown-cmd error = %q, want hint for attach", err.Error())
	}
}

func TestCLIAttachLocalModeAndNoArgsUseLocalDaemon(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "zero args", args: []string{"termcast-browser"}},
		{name: "attach without host", args: []string{"termcast-browser", "attach"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()

			t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
			err := Run(ctx, tc.args)
			if err != nil {
				t.Fatalf("Run(%v) with canceled ctx error = %v, want nil (clean local cancel)", tc.args, err)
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
