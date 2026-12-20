//go:build linux

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeFFmpegShim struct {
	BinDir  string
	LogPath string
}

func writeHWFallbackFFmpegShim(t *testing.T, realFFmpeg string) fakeFFmpegShim {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "fake-ffmpeg-bin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s) error = %v", dir, err)
	}
	logPath := filepath.Join(t.TempDir(), "ffmpeg.log")
	script := fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
case " $* " in
  *" -c:v h264_nvenc "*|*" -c:v h264_vaapi "*|*" -c:v h264_videotoolbox "*)
    echo "simulated hardware encoder unavailable" >&2
    exit 1
    ;;
esac
exec %q "$@"
`, logPath, realFFmpeg)

	shimPath := filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(shimPath, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile(%s) error = %v", shimPath, err)
	}
	return fakeFFmpegShim{BinDir: dir, LogPath: logPath}
}

func (s fakeFFmpegShim) ReadLog(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(s.LogPath)
	if err != nil {
		t.Fatalf("ReadFile(%s) error = %v", s.LogPath, err)
	}
	return string(data)
}

func envWithPrependedPath(baseEnv []string, dir string) []string {
	out := make([]string, 0, len(baseEnv)+1)
	replaced := false
	for _, kv := range baseEnv {
		if rest, ok := strings.CutPrefix(kv, "PATH="); ok {
			out = append(out, "PATH="+dir+string(os.PathListSeparator)+rest)
			replaced = true
			continue
		}
		out = append(out, kv)
	}
	if !replaced {
		out = append(out, "PATH="+dir)
	}
	return out
}

type serveWithEnvOptions struct {
	env  []string
	args []string
}

func (h *Harness) startServeWithEnv(t *testing.T, ctx context.Context, opts serveWithEnvOptions) {
	t.Helper()
	args := []string{
		"serve",
		"--socket", h.SocketPath,
		"--user-data-dir", filepath.Join(h.TempDir, "profile"),
	}
	args = append(args, opts.args...)

	cmd := exec.Command(h.BinaryPath, args...)
	cmd.Env = opts.env
	if err := cmd.Start(); err != nil {
		t.Fatalf("start serve: %v", err)
	}
	t.Cleanup(func() {
		h.StopDaemon()
		_ = cmd.Wait()
	})
	if err := h.WaitForSocket(ctx, 15*time.Second); err != nil {
		t.Fatalf("WaitForSocket() error = %v", err)
	}
}

func startSplitRedBluePage(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><body style="margin:0;padding:0;display:flex;width:100vw;height:100vh;overflow:hidden;">
<div style="width:50%;height:100%;background:#dc1e1e;"></div>
<div style="width:50%;height:100%;background:#1e3cdc;"></div>
</body></html>`))
	}))
	t.Cleanup(srv.Close)
	return srv
}
