package plugin_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lw396/termcast-browser/internal/plugin"
)

func TestHerdrAdapterInstallModesDryRunAndUninstall(t *testing.T) {
	root := t.TempDir()
	xdgConfig := filepath.Join(root, "xdg-config")
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}
	fakeHerdr := filepath.Join(binDir, "herdr")
	if err := os.WriteFile(fakeHerdr, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("write fake herdr: %v", err)
	}

	t.Setenv("XDG_CONFIG_HOME", xdgConfig)
	t.Setenv("HERDR_CONFIG_PATH", "")
	t.Setenv("HERDR_ENV", "")
	t.Setenv("PATH", binDir)

	adapter := plugin.NewHerdrAdapter()
	det := adapter.Detect(t.Context())
	if !det.Detected || det.BinaryPath != fakeHerdr {
		t.Fatalf("Detect() = %+v, want detected at %s", det, fakeHerdr)
	}

	cfgPath := filepath.Join(xdgConfig, "herdr", "config.toml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatalf("mkdir herdr config: %v", err)
	}
	origCfg := "[ui]\naccent = \"cyan\"\n\n[advanced]\nscrollback_limit_bytes = 5000000\n"
	if err := os.WriteFile(cfgPath, []byte(origCfg), 0o644); err != nil {
		t.Fatalf("write orig config.toml: %v", err)
	}

	// Dry-run does not modify config.toml.
	dryRes, err := adapter.Install(t.Context(), plugin.InstallOptions{DryRun: true})
	if err != nil {
		t.Fatalf("Install(dryRun) error = %v", err)
	}
	if !dryRes.Changed || !dryRes.DryRun || !strings.Contains(dryRes.Preview, "[[keys.command]]") {
		t.Fatalf("Install(dryRun) = %+v", dryRes)
	}
	if got, _ := os.ReadFile(cfgPath); string(got) != origCfg {
		t.Fatalf("dryRun modified config.toml")
	}

	// Default install uses split mode (type = "shell" calling plugin open herdr).
	res, err := adapter.Install(t.Context(), plugin.InstallOptions{})
	if err != nil {
		t.Fatalf("Install() error = %v", err)
	}
	if !res.Changed || res.BackupPath == "" {
		t.Fatalf("Install() = %+v, want Changed + BackupPath", res)
	}
	if bak, err := os.ReadFile(res.BackupPath); err != nil || string(bak) != origCfg {
		t.Fatalf("backup mismatch: got=%q err=%v", string(bak), err)
	}
	st := adapter.Status(t.Context())
	if !st.Detected || !st.Installed || st.Mode != "split" {
		t.Fatalf("Status() after split install = %+v", st)
	}

	// Idempotent second install.
	again, err := adapter.Install(t.Context(), plugin.InstallOptions{})
	if err != nil {
		t.Fatalf("second Install() error = %v", err)
	}
	if again.Changed || again.BackupPath != "" {
		t.Fatalf("second Install() = %+v, want unchanged with no backup", again)
	}

	// Reinstall in popup mode updates in place.
	popRes, err := adapter.Install(t.Context(), plugin.InstallOptions{Mode: "popup"})
	if err != nil {
		t.Fatalf("Install(popup) error = %v", err)
	}
	if !popRes.Changed {
		t.Fatalf("Install(popup) Changed = false, want true")
	}
	stPop := adapter.Status(t.Context())
	if !stPop.Installed || stPop.Mode != "popup" {
		t.Fatalf("Status() after popup install = %+v", stPop)
	}

	// Invalid mode fails.
	if _, err := adapter.Install(t.Context(), plugin.InstallOptions{Mode: "bogus"}); err == nil {
		t.Fatal("Install(bogus) error = nil, want error")
	}

	// Uninstall restores original config.toml verbatim.
	unRes, err := adapter.Uninstall(t.Context(), plugin.UninstallOptions{})
	if err != nil || !unRes.Removed {
		t.Fatalf("Uninstall() = (%+v, %v), want Removed=true", unRes, err)
	}
	afterCfg, err := os.ReadFile(cfgPath)
	if err != nil || string(afterCfg) != origCfg {
		t.Fatalf("after uninstall config.toml = %q (err=%v), want %q", string(afterCfg), err, origCfg)
	}
	if adapter.Status(t.Context()).Installed {
		t.Fatal("Status().Installed = true after uninstall")
	}
}

func TestHerdrAdapterInstalledConfigsPassRealHerdrCheck(t *testing.T) {
	realHerdr, err := exec.LookPath("herdr")
	if err != nil {
		t.Skip("herdr CLI not installed")
	}

	for _, mode := range []string{"split", "popup"} {
		t.Run(mode, func(t *testing.T) {
			cfgPath := filepath.Join(t.TempDir(), "config.toml")
			baseCfg := "[ui]\naccent = \"cyan\"\n\n[advanced]\nscrollback_limit_bytes = 5000000\n"
			if err := os.WriteFile(cfgPath, []byte(baseCfg), 0o644); err != nil {
				t.Fatalf("write base config: %v", err)
			}
			t.Setenv("HERDR_CONFIG_PATH", cfgPath)

			adapter := plugin.NewHerdrAdapter()
			if _, err := adapter.Install(t.Context(), plugin.InstallOptions{Mode: mode}); err != nil {
				t.Fatalf("Install(%s) error = %v", mode, err)
			}

			cmd := exec.CommandContext(t.Context(), realHerdr, "config", "check")
			cmd.Env = append(os.Environ(), "HERDR_CONFIG_PATH="+cfgPath)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("herdr config check (%s) failed: %v\n%s", mode, err, string(out))
			}
		})
	}
}
