//go:build linux

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/creack/pty"
	"github.com/lw396/termcast-browser/internal/chrome"
)

type LocalIsolatedEnv struct {
	Harness       *Harness
	RuntimeDir    string
	SSHMarkerPath string
	Env           []string
}

func NewLocalIsolatedEnv(t *testing.T, binaryPath, cdpAddr string) *LocalIsolatedEnv {
	t.Helper()

	chromeBin, err := chrome.DiscoverBinary()
	if err != nil {
		t.Fatalf("DiscoverBinary() before env isolation error = %v", err)
	}

	h := NewHarness(t, binaryPath)
	runtimeDir := filepath.Join(h.TempDir, "xdg-runtime")
	homeDir := filepath.Join(h.TempDir, "home")
	pwDir := filepath.Join(h.TempDir, "empty-pw")
	binDir := filepath.Join(h.TempDir, "bin")
	for _, dir := range []string{runtimeDir, homeDir, pwDir, binDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("MkdirAll(%s) error = %v", dir, err)
		}
	}

	if err := linkIsolatedChrome(chromeBin, binDir, pwDir); err != nil {
		t.Fatalf("linkIsolatedChrome(%s) error = %v", chromeBin, err)
	}

	sshMarker := filepath.Join(h.TempDir, "ssh-invoked.marker")
	if err := writeTrapSSH(filepath.Join(binDir, "ssh"), sshMarker); err != nil {
		t.Fatalf("writeTrapSSH() error = %v", err)
	}

	h.SocketPath = filepath.Join(runtimeDir, "termcast-browser.sock")
	if cdpAddr == "" {
		cdpAddr = "127.0.0.1:0"
	}

	env := replaceEnvVars(os.Environ(), map[string]string{
		"PATH":                    binDir,
		"HOME":                    homeDir,
		"PLAYWRIGHT_BROWSERS_PATH": pwDir,
		"XDG_RUNTIME_DIR":         runtimeDir,
		"XDG_DATA_HOME":           h.DataHome,
		"TERMCAST_CDP_ADDR":       cdpAddr,
	})

	return &LocalIsolatedEnv{
		Harness:       h,
		RuntimeDir:    runtimeDir,
		SSHMarkerPath: sshMarker,
		Env:           env,
	}
}

func (e *LocalIsolatedEnv) StartLocalPTY(ctx context.Context, size pty.Winsize, args ...string) (*PTYProcess, error) {
	return StartPTY(ctx, PTYConfig{
		Command: e.Harness.BinaryPath,
		Args:    args,
		Env:     e.Env,
		Size:    size,
	})
}

func (e *LocalIsolatedEnv) AssertSSHNotInvoked(t *testing.T) {
	t.Helper()
	data, err := os.ReadFile(e.SSHMarkerPath)
	if err == nil {
		t.Fatalf("local mode unexpectedly invoked ssh: %s", strings.TrimSpace(string(data)))
	}
	if !os.IsNotExist(err) {
		t.Fatalf("stat ssh marker %s: %v", e.SSHMarkerPath, err)
	}
}

func linkIsolatedChrome(chromeBin, binDir, pwDir string) error {
	base := filepath.Base(chromeBin)
	if strings.Contains(base, "headless") {
		dir := filepath.Join(pwDir, "chromium_headless_shell-1", "chrome-headless-shell-linux64")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		return os.Symlink(chromeBin, filepath.Join(dir, base))
	}
	return os.Symlink(chromeBin, filepath.Join(binDir, "chromium"))
}

func writeTrapSSH(path, markerPath string) error {
	script := fmt.Sprintf("#!/bin/sh\necho \"invoked: $*\" > %q\nexit 99\n", markerPath)
	return os.WriteFile(path, []byte(script), 0o755)
}

func replaceEnvVars(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if ok {
			if _, replaced := overrides[k]; replaced {
				continue
			}
		}
		out = append(out, kv)
	}
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	return out
}

func startSplitColorServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/green" {
			_, _ = w.Write([]byte(`<!doctype html><html><head><title>Local Green</title></head><body style="margin:0;background:#20c840;"></body></html>`))
			return
		}
		_, _ = w.Write([]byte(`<!doctype html>
<html>
<head><title>Local Split</title></head>
<body style="margin:0;display:flex;width:100vw;height:100vh;overflow:hidden;">
  <div style="width:50vw;height:100vh;background:#e02020;"></div>
  <div style="width:50vw;height:100vh;background:#2040e0;"></div>
</body>
</html>`))
	}))
	t.Cleanup(srv.Close)
	return srv
}
