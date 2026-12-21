package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lw396/termcast-browser/internal/plugin"
)

func TestCLIDoctorOutputsDependencyAndPluginStatus(t *testing.T) {
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}
	for _, name := range []string{"rex", "herdr"} {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatalf("write fake %s: %v", name, err)
		}
	}

	xdgCfg := filepath.Join(root, "xdg-config")
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("PATH", binDir)
	t.Setenv("PLAYWRIGHT_BROWSERS_PATH", filepath.Join(root, "empty-pw"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg-data"))
	t.Setenv("XDG_CONFIG_HOME", xdgCfg)
	t.Setenv("REX_CONFIG", "")
	t.Setenv("HERDR_CONFIG_PATH", "")

	if _, err := plugin.NewRexAdapter().Install(t.Context(), plugin.InstallOptions{}); err != nil {
		t.Fatalf("install rex fixture: %v", err)
	}

	var stdout, stderr bytes.Buffer
	err := runWithIO(t.Context(), []string{"termcast-browser", "doctor"}, appIO{stdout: &stdout, stderr: &stderr})
	if err != nil {
		t.Fatalf("doctor error = %v (stderr=%s)", err, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"Browser:",
		"FFmpeg:",
		"Hardware Encoder:",
		"Terminal:",
		"[OK] Plugin (rex): installed",
		"[INFO] Plugin (herdr): not installed (herdr detected)",
		"setup --plugin herdr",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("doctor stdout missing %q:\n%s", want, out)
		}
	}
}
