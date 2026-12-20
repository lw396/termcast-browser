package cli

import (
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
