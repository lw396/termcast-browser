//go:build linux

package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestE2EPluginSetupIdempotencyBackupDryRunUninstallAndDoctor(t *testing.T) {
	env := newIsolatedPluginEnv(t)
	env.writeShim(t, "rex", "#!/bin/sh\nexit 0\n")
	env.writeShim(t, "herdr", "#!/bin/sh\nexit 0\n")

	rexCfg := filepath.Join(env.configHome, "rex", "init.lua")
	rexScript := filepath.Join(env.configHome, "rex", "termcast-browser.lua")
	herdrCfg := filepath.Join(env.configHome, "herdr", "config.toml")
	for _, path := range []string{rexCfg, herdrCfg} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", path, err)
		}
	}
	origRex := "-- user rex config\nrex.bind(\"ctrl+k\", \"noop\")\n"
	origHerdr := "[ui]\naccent = \"cyan\"\n"
	if err := os.WriteFile(rexCfg, []byte(origRex), 0o644); err != nil {
		t.Fatalf("write orig rex: %v", err)
	}
	if err := os.WriteFile(herdrCfg, []byte(origHerdr), 0o644); err != nil {
		t.Fatalf("write orig herdr: %v", err)
	}

	// 1. Doctor before install reports detected multiplexers as not installed.
	docBefore, err := env.runBinary(t.Context(), testBinaryPath, "doctor")
	if err != nil {
		t.Fatalf("doctor (before) error = %v\nstdout=%s\nstderr=%s", err, docBefore.Stdout, docBefore.Stderr)
	}
	if !strings.Contains(docBefore.Stdout, "Plugin (rex): not installed (rex detected)") ||
		!strings.Contains(docBefore.Stdout, "Plugin (herdr): not installed (herdr detected)") {
		t.Fatalf("doctor (before) output unexpected:\n%s", docBefore.Stdout)
	}

	// 2. Dry-run previews changes without modifying disk or creating backups.
	dryRes, err := env.runBinary(t.Context(), testBinaryPath, "setup", "--plugin", "all", "--dry-run")
	if err != nil {
		t.Fatalf("setup --dry-run error = %v\nstderr=%s", err, dryRes.Stderr)
	}
	if !strings.Contains(dryRes.Stdout, "dry-run (changes planned)") ||
		!strings.Contains(dryRes.Stdout, "[[keys.command]]") ||
		!strings.Contains(dryRes.Stdout, "termcast-browser.lua") {
		t.Fatalf("setup --dry-run stdout unexpected:\n%s", dryRes.Stdout)
	}
	if got, _ := os.ReadFile(rexCfg); string(got) != origRex {
		t.Fatalf("dry-run modified rex init.lua")
	}
	if got, _ := os.ReadFile(herdrCfg); string(got) != origHerdr {
		t.Fatalf("dry-run modified herdr config.toml")
	}
	if _, err := os.Stat(rexScript); !os.IsNotExist(err) {
		t.Fatalf("dry-run created %s", rexScript)
	}
	if countBackups(t, rexCfg) != 0 || countBackups(t, herdrCfg) != 0 {
		t.Fatalf("dry-run created backup files")
	}

	// 3. Real install via auto-detection (`--plugin all`) installs both and creates backups.
	instRes, err := env.runBinary(t.Context(), testBinaryPath, "setup", "--plugin", "all")
	if err != nil {
		t.Fatalf("setup --plugin all error = %v\nstderr=%s", err, instRes.Stderr)
	}
	if !strings.Contains(instRes.Stdout, "Plugin (rex):") || !strings.Contains(instRes.Stdout, "Plugin (herdr):") {
		t.Fatalf("setup stdout unexpected:\n%s", instRes.Stdout)
	}
	if countBackups(t, rexCfg) != 1 || countBackups(t, herdrCfg) != 1 {
		t.Fatalf("expected 1 backup each, got rex=%d herdr=%d", countBackups(t, rexCfg), countBackups(t, herdrCfg))
	}
	if _, err := os.Stat(rexScript); err != nil {
		t.Fatalf("embedded rex lua script not written: %v", err)
	}

	// Validate installed configs with real rex and herdr CLIs if available on host.
	verifyInstalledConfigsWithRealCLIs(t, rexCfg, herdrCfg)

	// 4. Second run is strictly idempotent (no new backups, up to date).
	againRes, err := env.runBinary(t.Context(), testBinaryPath, "setup", "--plugin", "all")
	if err != nil {
		t.Fatalf("second setup error = %v\nstderr=%s", err, againRes.Stderr)
	}
	if !strings.Contains(againRes.Stdout, "up to date") {
		t.Fatalf("second setup stdout = %q, want up to date", againRes.Stdout)
	}
	if countBackups(t, rexCfg) != 1 || countBackups(t, herdrCfg) != 1 {
		t.Fatalf("idempotent run created extra backups: rex=%d herdr=%d", countBackups(t, rexCfg), countBackups(t, herdrCfg))
	}

	// 5. Doctor after install shows both plugins installed.
	docAfter, err := env.runBinary(t.Context(), testBinaryPath, "doctor")
	if err != nil {
		t.Fatalf("doctor (after) error = %v", err)
	}
	if !strings.Contains(docAfter.Stdout, "[OK] Plugin (rex): installed") ||
		!strings.Contains(docAfter.Stdout, "[OK] Plugin (herdr): installed") {
		t.Fatalf("doctor (after) output unexpected:\n%s", docAfter.Stdout)
	}

	// 6. Uninstall restores exact original configs and deletes embedded Lua script.
	unRes, err := env.runBinary(t.Context(), testBinaryPath, "setup", "--plugin", "all", "--uninstall")
	if err != nil {
		t.Fatalf("setup --uninstall error = %v\nstderr=%s", err, unRes.Stderr)
	}
	if got, err := os.ReadFile(rexCfg); err != nil || string(got) != origRex {
		t.Fatalf("rex init.lua after uninstall = %q (err=%v), want %q", string(got), err, origRex)
	}
	if got, err := os.ReadFile(herdrCfg); err != nil || string(got) != origHerdr {
		t.Fatalf("herdr config.toml after uninstall = %q (err=%v), want %q", string(got), err, origHerdr)
	}
	if _, err := os.Stat(rexScript); !os.IsNotExist(err) {
		t.Fatalf("rex script %s still exists after uninstall", rexScript)
	}
}

func TestE2EPluginOpenHerdrSplitAndPopupSSHAndLocal(t *testing.T) {
	t.Run("split mode with SSH host", func(t *testing.T) {
		env := newIsolatedPluginEnv(t)
		_, logPath := writeFakeHerdrOpenShim(t, herdrOpenShimSpec{
			env:         env,
			processJSON: `{"id":"1","result":{"type":"pane_process_info","process_info":{"pane_id":"w1:p1","foreground_processes":[{"pid":401,"name":"ssh","argv":["ssh","-p","2222","alice@devbox"]}]}}}`,
			splitJSON:   `{"id":"2","result":{"type":"pane_info","pane":{"pane_id":"w1:p2"}}}`,
		})
		res, err := env.runBinary(t.Context(), testBinaryPath, "plugin", "open", "herdr")
		if err != nil {
			t.Fatalf("plugin open herdr (ssh split) error = %v\nstderr=%s", err, res.Stderr)
		}
		calls := readLogLines(t, logPath)
		wantRun := "pane run w1:p2 exec termcast-browser attach alice@devbox"
		if !slices.Contains(calls, wantRun) {
			t.Fatalf("herdr calls = %q, missing %q", calls, wantRun)
		}
	})

	t.Run("split mode falls back to local without SSH", func(t *testing.T) {
		env := newIsolatedPluginEnv(t)
		_, logPath := writeFakeHerdrOpenShim(t, herdrOpenShimSpec{
			env:         env,
			processJSON: `{"id":"1","result":{"type":"pane_process_info","process_info":{"pane_id":"w1:p3","foreground_processes":[{"pid":402,"name":"bash","argv":["bash"]}]}}}`,
			splitJSON:   `{"id":"2","result":{"type":"pane_info","pane":{"pane_id":"w1:p4"}}}`,
		})
		res, err := env.runBinary(t.Context(), testBinaryPath, "plugin", "open", "herdr")
		if err != nil {
			t.Fatalf("plugin open herdr (local split) error = %v\nstderr=%s", err, res.Stderr)
		}
		calls := readLogLines(t, logPath)
		wantRun := "pane run w1:p4 exec termcast-browser attach"
		if !slices.Contains(calls, wantRun) {
			t.Fatalf("herdr calls = %q, missing %q", calls, wantRun)
		}
	})

	t.Run("popup mode with SSH and local fallback", func(t *testing.T) {
		env := newIsolatedPluginEnv(t)
		fakeAttach := env.writeShim(t, "fake-attach", "#!/bin/sh\nprintf 'POPUP:%s\n' \"$*\"\n")

		// SSH scenario
		writeFakeHerdrOpenShim(t, herdrOpenShimSpec{
			env:         env,
			processJSON: `{"result":{"process_info":{"pane_id":"w1:p5","foreground_processes":[{"pid":501,"name":"ssh","cmdline":"ssh bob@prod-1"}]}}}`,
			splitJSON:   `{}`,
		})
		resSSH, err := env.runBinary(t.Context(), testBinaryPath, "plugin", "open", "herdr", "--mode", "popup", "--bin", fakeAttach)
		if err != nil {
			t.Fatalf("plugin open herdr (ssh popup) error = %v\nstderr=%s", err, resSSH.Stderr)
		}
		if strings.TrimSpace(resSSH.Stdout) != "POPUP:attach bob@prod-1" {
			t.Fatalf("popup ssh stdout = %q, want POPUP:attach bob@prod-1", resSSH.Stdout)
		}

		// Local fallback scenario
		writeFakeHerdrOpenShim(t, herdrOpenShimSpec{
			env:         env,
			processJSON: `{"result":{"process_info":{"pane_id":"w1:p6","foreground_processes":[{"pid":502,"name":"zsh","argv":["zsh"]}]}}}`,
			splitJSON:   `{}`,
		})
		resLocal, err := env.runBinary(t.Context(), testBinaryPath, "plugin", "open", "herdr", "--mode", "popup", "--bin", fakeAttach)
		if err != nil {
			t.Fatalf("plugin open herdr (local popup) error = %v\nstderr=%s", err, resLocal.Stderr)
		}
		if strings.TrimSpace(resLocal.Stdout) != "POPUP:attach" {
			t.Fatalf("popup local stdout = %q, want POPUP:attach", resLocal.Stdout)
		}
	})
}

func verifyInstalledConfigsWithRealCLIs(t *testing.T, rexCfg, herdrCfg string) {
	t.Helper()
	if realRex, err := exec.LookPath("rex"); err == nil {
		out, err := exec.CommandContext(t.Context(), realRex, "config", "check", "--json", rexCfg).CombinedOutput()
		if err != nil {
			t.Fatalf("real rex config check failed: %v\n%s", err, string(out))
		}
	}
	if realHerdr, err := exec.LookPath("herdr"); err == nil {
		cmd := exec.CommandContext(t.Context(), realHerdr, "config", "check")
		cmd.Env = append(os.Environ(), "HERDR_CONFIG_PATH="+herdrCfg)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("real herdr config check failed: %v\n%s", err, string(out))
		}
	}
}
