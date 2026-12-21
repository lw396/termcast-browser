package cli

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lw396/termcast-browser/internal/version"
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

func TestCLIVersionFlagsOutputInjectedVersion(t *testing.T) {
	origVersion, origCommit, origDate := version.Version, version.Commit, version.Date
	t.Cleanup(func() {
		version.Version = origVersion
		version.Commit = origCommit
		version.Date = origDate
	})

	version.Version = "v0.2.0"
	version.Commit = "abc1234"
	version.Date = "2026-01-02T03:04:05Z"

	want := "termcast-browser version v0.2.0 (commit abc1234, built 2026-01-02T03:04:05Z)\n"
	for _, flag := range []string{"--version", "-v"} {
		t.Run(flag, func(t *testing.T) {
			var out bytes.Buffer
			if err := runWithIO(t.Context(), []string{"termcast-browser", flag}, appIO{stdout: &out}); err != nil {
				t.Fatalf("runWithIO(%s) error = %v", flag, err)
			}
			if got := out.String(); got != want {
				t.Fatalf("runWithIO(%s) output = %q, want %q", flag, got, want)
			}
		})
	}
}
