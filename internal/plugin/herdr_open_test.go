package plugin_test

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lw396/termcast-browser/internal/plugin"
)

type mockHerdrCLI struct {
	binPath string
	logPath string
}

func newMockHerdrCLI(t *testing.T, processJSON, splitJSON string) *mockHerdrCLI {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "herdr.log")
	binPath := filepath.Join(dir, "herdr")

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
printf 'unexpected mock herdr args: %%s\n' "$*" >&2
exit 1
`, logPath, processJSON, splitJSON)

	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock herdr: %v", err)
	}
	return &mockHerdrCLI{binPath: binPath, logPath: logPath}
}

func (m *mockHerdrCLI) calls(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(m.logPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("read herdr log: %v", err)
	}
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}

func TestHerdrOpenSplitWithSSH(t *testing.T) {
	mock := newMockHerdrCLI(
		t,
		`{"id":"1","result":{"type":"pane_process_info","process_info":{"pane_id":"w1:p1","shell_pid":100,"foreground_processes":[{"pid":200,"name":"ssh","argv0":"ssh","argv":["ssh","-p","2222","alice@devbox"]}]}}}`,
		`{"id":"2","result":{"type":"pane_info","pane":{"pane_id":"w1:p2","terminal_id":"t2","workspace_id":"w1","tab_id":"w1:t1","focused":true,"agent_status":"idle","revision":1}}}`,
	)
	t.Setenv("HERDR_PANE_ID", "w1:p1")

	adapter := plugin.NewHerdrAdapter()
	res, err := adapter.Open(t.Context(), plugin.OpenOptions{
		HerdrBin: mock.binPath,
		Bin:      "/opt/bin/termcast-browser",
	})
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	if res.Mode != plugin.HerdrModeSplit || res.Target != "alice@devbox" || res.PaneID != "w1:p2" {
		t.Fatalf("Open() = %+v", res)
	}
	calls := mock.calls(t)
	if len(calls) != 3 {
		t.Fatalf("herdr calls = %q, want 3 calls", calls)
	}
	if !strings.Contains(calls[1], "pane split --direction right --ratio 0.50 --focus --pane w1:p1") {
		t.Fatalf("split call = %q", calls[1])
	}
	if calls[2] != "pane run w1:p2 exec /opt/bin/termcast-browser attach alice@devbox" {
		t.Fatalf("run call = %q", calls[2])
	}
}

func TestHerdrOpenSplitFallsBackToLocalWithoutSSH(t *testing.T) {
	mock := newMockHerdrCLI(
		t,
		`{"id":"1","result":{"type":"pane_process_info","process_info":{"pane_id":"w1:p5","shell_pid":100,"foreground_processes":[{"pid":100,"name":"fish","argv":["fish"]}]}}}`,
		`{"id":"2","result":{"type":"pane_info","pane":{"pane_id":"w1:p6"}}}`,
	)
	t.Setenv("HERDR_PANE_ID", "")

	adapter := plugin.NewHerdrAdapter()
	res, err := adapter.Open(t.Context(), plugin.OpenOptions{
		HerdrBin: mock.binPath,
	})
	if err != nil {
		t.Fatalf("Open(local) error = %v", err)
	}
	if res.Mode != plugin.HerdrModeSplit || res.Target != "local" || res.PaneID != "w1:p6" {
		t.Fatalf("Open(local) = %+v", res)
	}
	calls := mock.calls(t)
	if len(calls) != 3 {
		t.Fatalf("herdr calls = %q, want 3", calls)
	}
	if calls[2] != "pane run w1:p6 exec termcast-browser attach" {
		t.Fatalf("run call = %q, want local attach without host", calls[2])
	}
}

func TestHerdrOpenPopupExecutesAttachDirectly(t *testing.T) {
	mock := newMockHerdrCLI(
		t,
		`{"result":{"process_info":{"pane_id":"w1:p9","foreground_processes":[{"pid":300,"name":"ssh","cmdline":"ssh -i /key bob@gpu-1"}]}}}`,
		`{}`,
	)
	fakeBin := filepath.Join(t.TempDir(), "fake-termcast")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nprintf 'ATTACH:%s\n' \"$*\"\n"), 0o755); err != nil {
		t.Fatalf("write fake bin: %v", err)
	}

	var out bytes.Buffer
	adapter := plugin.NewHerdrAdapter()
	res, err := adapter.Open(t.Context(), plugin.OpenOptions{
		Mode:     plugin.HerdrModePopup,
		HerdrBin: mock.binPath,
		Bin:      fakeBin,
		Stdout:   &out,
		Stderr:   &out,
	})
	if err != nil {
		t.Fatalf("Open(popup) error = %v", err)
	}
	if res.Mode != plugin.HerdrModePopup || res.Target != "bob@gpu-1" {
		t.Fatalf("Open(popup) = %+v", res)
	}
	if strings.TrimSpace(out.String()) != "ATTACH:attach bob@gpu-1" {
		t.Fatalf("popup stdout = %q, want ATTACH:attach bob@gpu-1", out.String())
	}
	for _, call := range mock.calls(t) {
		if strings.Contains(call, "pane split") || strings.Contains(call, "pane run") {
			t.Fatalf("popup mode unexpectedly called split/run: %q", call)
		}
	}
}

func TestHerdrOpenDryRunDoesNotMutatePanes(t *testing.T) {
	mock := newMockHerdrCLI(
		t,
		`{"result":{"process_info":{"pane_id":"w1:p3","foreground_processes":[{"pid":100,"name":"zsh","argv":["zsh"]}]}}}`,
		`{}`,
	)
	adapter := plugin.NewHerdrAdapter()
	res, err := adapter.Open(t.Context(), plugin.OpenOptions{
		HerdrBin: mock.binPath,
		DryRun:   true,
	})
	if err != nil {
		t.Fatalf("Open(dryRun) error = %v", err)
	}
	if res.Target != "local" || len(res.Commands) != 2 {
		t.Fatalf("Open(dryRun) = %+v", res)
	}
	for _, call := range mock.calls(t) {
		if strings.Contains(call, "pane split") || strings.Contains(call, "pane run") {
			t.Fatalf("dryRun called mutating command: %q", call)
		}
	}
}
