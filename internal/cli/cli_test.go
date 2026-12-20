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

func TestCLIAttachRequiresHost(t *testing.T) {
	err := Run(t.Context(), []string{"termcast-browser", "attach"})
	if err == nil {
		t.Fatal("cli attach without host error = nil, want error")
	}
	if !strings.Contains(err.Error(), "<ssh-host>") {
		t.Fatalf("cli attach error = %q, want missing <ssh-host> message", err.Error())
	}
}
