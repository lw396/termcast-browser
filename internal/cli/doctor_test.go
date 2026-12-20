package cli

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIDoctorOutputsDependencyStatus(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("PATH", filepath.Join(root, "empty-bin"))
	t.Setenv("PLAYWRIGHT_BROWSERS_PATH", filepath.Join(root, "empty-pw"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg-data"))

	var stdout, stderr bytes.Buffer
	err := runWithIO(t.Context(), []string{"termcast-browser", "doctor"}, appIO{stdout: &stdout, stderr: &stderr})
	if err != nil {
		t.Fatalf("doctor error = %v (stderr=%s)", err, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{"Browser:", "FFmpeg:", "Hardware Encoder:", "Terminal:", "Plugin (rex):", "Plugin (herdr):"} {
		if !strings.Contains(out, want) {
			t.Fatalf("doctor stdout missing %q:\n%s", want, out)
		}
	}
}
