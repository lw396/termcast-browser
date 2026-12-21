package plugin_test

import (
	json "encoding/json/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lw396/termcast-browser/internal/plugin"
	rexplugin "github.com/lw396/termcast-browser/plugins/rex"
)

func TestRexAdapterInstallIdempotentDryRunAndUninstall(t *testing.T) {
	root := t.TempDir()
	xdgConfig := filepath.Join(root, "xdg-config")
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}
	fakeRex := filepath.Join(binDir, "rex")
	if err := os.WriteFile(fakeRex, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write fake rex: %v", err)
	}

	t.Setenv("XDG_CONFIG_HOME", xdgConfig)
	t.Setenv("REX_CONFIG", "")
	t.Setenv("PATH", binDir)
	t.Setenv("TERM_PROGRAM", "")

	adapter := plugin.NewRexAdapter()
	det := adapter.Detect(t.Context())
	if !det.Detected || det.BinaryPath != fakeRex {
		t.Fatalf("Detect() = %+v, want detected at %s", det, fakeRex)
	}

	// Pre-populate user init.lua.
	cfgPath := filepath.Join(xdgConfig, "rex", "init.lua")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatalf("mkdir rex config: %v", err)
	}
	origCfg := "-- user custom rex config\nrex.bind(\"ctrl+a\", \"noop\")\n"
	if err := os.WriteFile(cfgPath, []byte(origCfg), 0o644); err != nil {
		t.Fatalf("write orig init.lua: %v", err)
	}

	// Dry-run does not modify disk.
	dryRes, err := adapter.Install(t.Context(), plugin.InstallOptions{DryRun: true})
	if err != nil {
		t.Fatalf("Install(dryRun) error = %v", err)
	}
	if !dryRes.Changed || !dryRes.DryRun || dryRes.Preview == "" {
		t.Fatalf("Install(dryRun) = %+v", dryRes)
	}
	if _, err := os.Stat(dryRes.ScriptPath); !os.IsNotExist(err) {
		t.Fatalf("dryRun created script file %s", dryRes.ScriptPath)
	}

	// Real install writes script, backs up init.lua, and inserts marker block.
	res, err := adapter.Install(t.Context(), plugin.InstallOptions{})
	if err != nil {
		t.Fatalf("Install() error = %v", err)
	}
	if !res.Changed || res.BackupPath == "" || res.ScriptPath == "" {
		t.Fatalf("Install() = %+v, want Changed + BackupPath + ScriptPath", res)
	}
	scriptBytes, err := os.ReadFile(res.ScriptPath)
	if err != nil || string(scriptBytes) != string(rexplugin.EmbeddedInitLua) {
		t.Fatalf("extracted script mismatch: err=%v len=%d", err, len(scriptBytes))
	}
	bakBytes, err := os.ReadFile(res.BackupPath)
	if err != nil || string(bakBytes) != origCfg {
		t.Fatalf("backup mismatch: got=%q err=%v", string(bakBytes), err)
	}

	st := adapter.Status(t.Context())
	if !st.Detected || !st.Installed {
		t.Fatalf("Status() after install = %+v, want detected+installed", st)
	}

	// Idempotent second install makes no changes and creates no backup.
	again, err := adapter.Install(t.Context(), plugin.InstallOptions{})
	if err != nil {
		t.Fatalf("second Install() error = %v", err)
	}
	if again.Changed || again.BackupPath != "" {
		t.Fatalf("second Install() = %+v, want unchanged with no backup", again)
	}

	// Uninstall restores exact original config and removes managed Lua script.
	unRes, err := adapter.Uninstall(t.Context(), plugin.UninstallOptions{})
	if err != nil {
		t.Fatalf("Uninstall() error = %v", err)
	}
	if !unRes.Removed {
		t.Fatalf("Uninstall() = %+v, want Removed=true", unRes)
	}
	afterCfg, err := os.ReadFile(cfgPath)
	if err != nil || string(afterCfg) != origCfg {
		t.Fatalf("after uninstall init.lua = %q (err=%v), want %q", string(afterCfg), err, origCfg)
	}
	if _, err := os.Stat(res.ScriptPath); !os.IsNotExist(err) {
		t.Fatalf("script %s still exists after uninstall", res.ScriptPath)
	}
	stAfter := adapter.Status(t.Context())
	if stAfter.Installed {
		t.Fatalf("Status() after uninstall = %+v, want Installed=false", stAfter)
	}
}

func TestRexAdapterInstalledConfigPassesRealRexCheck(t *testing.T) {
	realRex, err := exec.LookPath("rex")
	if err != nil {
		t.Skip("rex CLI not installed")
	}

	xdgConfig := filepath.Join(t.TempDir(), "xdg-config")
	t.Setenv("XDG_CONFIG_HOME", xdgConfig)
	t.Setenv("REX_CONFIG", "")

	adapter := plugin.NewRexAdapter()
	res, err := adapter.Install(t.Context(), plugin.InstallOptions{})
	if err != nil {
		t.Fatalf("Install() error = %v", err)
	}

	out, err := exec.CommandContext(t.Context(), realRex, "config", "check", "--json", res.ConfigPath).CombinedOutput()
	if err != nil {
		t.Fatalf("rex config check failed: %v\n%s", err, string(out))
	}
	var report struct {
		Exists      bool  `json:"exists"`
		Bindings    int   `json:"bindings"`
		Actions     []any `json:"actions"`
		Diagnostics []any `json:"diagnostics"`
	}
	if err := json.Unmarshal(out, &report); err != nil {
		t.Fatalf("decode rex config check: %v", err)
	}
	if !report.Exists || report.Bindings != 1 || len(report.Actions) != 1 || len(report.Diagnostics) != 0 {
		t.Fatalf("unexpected rex config check report: %+v", report)
	}
	content, _ := os.ReadFile(res.ConfigPath)
	if !strings.Contains(string(content), "termcast-browser.lua") {
		t.Fatalf("init.lua missing embedded script reference:\n%s", string(content))
	}
}
