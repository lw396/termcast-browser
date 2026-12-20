//go:build linux

package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type isolatedPluginEnv struct {
	root       string
	homeDir    string
	configHome string
	dataHome   string
	binDir     string
	env        []string
}

func newIsolatedPluginEnv(t *testing.T) *isolatedPluginEnv {
	t.Helper()
	root, err := os.MkdirTemp("", "tb-plugin-*")
	if err != nil {
		t.Fatalf("MkdirTemp() error = %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })

	homeDir := filepath.Join(root, "home")
	configHome := filepath.Join(root, "xdg-config")
	dataHome := filepath.Join(root, "xdg-data")
	binDir := filepath.Join(root, "bin")
	pwDir := filepath.Join(root, "empty-pw")

	for _, dir := range []string{homeDir, configHome, dataHome, binDir, pwDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("MkdirAll(%s) error = %v", dir, err)
		}
	}

	env := replaceEnvVars(os.Environ(), map[string]string{
		"HOME":                     homeDir,
		"XDG_CONFIG_HOME":          configHome,
		"XDG_DATA_HOME":            dataHome,
		"PATH":                     binDir,
		"PLAYWRIGHT_BROWSERS_PATH": pwDir,
		"REX_CONFIG":               "",
		"HERDR_CONFIG_PATH":        "",
		"HERDR_ENV":                "",
		"HERDR_PANE_ID":            "",
		"TERM_PROGRAM":             "",
		"TERM":                     "dumb",
	})
	return &isolatedPluginEnv{
		root:       root,
		homeDir:    homeDir,
		configHome: configHome,
		dataHome:   dataHome,
		binDir:     binDir,
		env:        env,
	}
}

func (e *isolatedPluginEnv) writeShim(t *testing.T, name, script string) string {
	t.Helper()
	path := filepath.Join(e.binDir, name)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write shim %s: %v", name, err)
	}
	return path
}

func (e *isolatedPluginEnv) runBinary(ctx context.Context, binaryPath string, args ...string) (CommandResult, error) {
	cmd := exec.CommandContext(ctx, binaryPath, args...)
	cmd.Env = e.env
	return runCommand(cmd)
}

type herdrOpenShimSpec struct {
	env         *isolatedPluginEnv
	processJSON string
	splitJSON   string
}

func writeFakeHerdrOpenShim(t *testing.T, spec herdrOpenShimSpec) (string, string) {
	t.Helper()
	logPath := filepath.Join(spec.env.root, fmt.Sprintf("herdr-%s.log", sanitizeTestName(t.Name())))
	script := fmt.Sprintf(`#!/bin/sh
set -eu
printf '%%s\n' "$*" >> %q
if [ "${1:-}" = "pane" ]; then
  case "${2:-}" in
    process-info)
      printf '%%s\n' %q
      exit 0
      ;;
    split)
      printf '%%s\n' %q
      exit 0
      ;;
    run)
      exit 0
      ;;
  esac
fi
printf 'unexpected herdr args: %%s\n' "$*" >&2
exit 1
`, logPath, spec.processJSON, spec.splitJSON)
	return spec.env.writeShim(t, "herdr", script), logPath
}

func readLogLines(t *testing.T, logPath string) []string {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("read log %s: %v", logPath, err)
	}
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}

func countBackups(t *testing.T, configPath string) int {
	t.Helper()
	matches, err := filepath.Glob(configPath + ".termcast-browser.bak.*")
	if err != nil {
		t.Fatalf("Glob backups: %v", err)
	}
	return len(matches)
}

func sanitizeTestName(name string) string {
	r := strings.NewReplacer("/", "_", " ", "_")
	return r.Replace(name)
}
