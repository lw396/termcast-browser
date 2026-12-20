package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lw396/termcast-browser/internal/plugin"
)

func TestCLIPluginOpenHerdrAndList(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "herdr.log")
	fakeHerdr := filepath.Join(dir, "herdr")
	script := `#!/bin/sh
set -eu
printf '%s\n' "$*" >> "` + logPath + `"
if [ "${1:-}" = "pane" ] && [ "${2:-}" = "process-info" ]; then
  printf '{"result":{"process_info":{"pane_id":"w1:p1","foreground_processes":[{"pid":42,"name":"ssh","argv":["ssh","alice@devbox"]}]}}}\n'
  exit 0
fi
if [ "${1:-}" = "pane" ] && [ "${2:-}" = "split" ]; then
  printf '{"result":{"pane":{"pane_id":"w1:p2"}}}\n'
  exit 0
fi
if [ "${1:-}" = "pane" ] && [ "${2:-}" = "run" ]; then
  exit 0
fi
exit 1
`
	if err := os.WriteFile(fakeHerdr, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake herdr: %v", err)
	}

	var stdout, stderr bytes.Buffer
	streams := appIO{stdout: &stdout, stderr: &stderr}
	err := runWithIO(t.Context(), []string{
		"termcast-browser", "plugin", "open", "herdr",
		"--herdr-bin", fakeHerdr,
	}, streams)
	if err != nil {
		t.Fatalf("plugin open herdr error = %v (stderr=%s)", err, stderr.String())
	}
	logBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read herdr log: %v", err)
	}
	if !strings.Contains(string(logBytes), "pane run w1:p2 exec termcast-browser attach alice@devbox") {
		t.Fatalf("herdr log = %q", string(logBytes))
	}

	// Non-opener adapter returns ErrOpenNotSupported.
	err = runWithIO(t.Context(), []string{"termcast-browser", "plugin", "open", "rex"}, streams)
	if !errors.Is(err, plugin.ErrOpenNotSupported) {
		t.Fatalf("plugin open rex error = %v, want ErrOpenNotSupported", err)
	}

	// plugin list prints registered adapters.
	stdout.Reset()
	if err := runWithIO(t.Context(), []string{"termcast-browser", "plugin", "list"}, streams); err != nil {
		t.Fatalf("plugin list error = %v", err)
	}
	if !strings.Contains(stdout.String(), "rex") || !strings.Contains(stdout.String(), "herdr") {
		t.Fatalf("plugin list stdout = %q", stdout.String())
	}
}
