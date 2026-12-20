//go:build linux

package e2e

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
)

func TestE2ESetupAutoDownloadLiveProgressAndReuse(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	fix := newSetupFixture(t, setupFixtureOptions{chunkDelay: 25 * time.Millisecond})
	env := newIsolatedSetupEnv(t, fix.server.URL+"/cft", fix.server.URL+"/ffmpeg")

	res, err := env.runBinary(ctx, testBinaryPath, "setup")
	if err != nil {
		t.Fatalf("setup failed: %v\nstdout: %s\nstderr: %s", err, res.Stdout, res.Stderr)
	}

	for _, want := range []string{"Browser:", "FFmpeg:", "(installed)"} {
		if !strings.Contains(res.Stdout, want) {
			t.Fatalf("setup stdout missing %q:\n%s", want, res.Stdout)
		}
	}
	for _, want := range []string{"[1/2]", "[2/2]", "Chrome for Testing", "static ffmpeg", "100%", "MB/s"} {
		if !strings.Contains(res.Stderr, want) {
			t.Fatalf("setup stderr missing %q:\n%s", want, res.Stderr)
		}
	}

	assertNoHiddenTempFiles(t, filepath.Join(env.dataHome, "termcast-browser", "browsers"))
	assertNoHiddenTempFiles(t, filepath.Join(env.dataHome, "termcast-browser", "ffmpeg"))

	hitsBefore := fix.hits.Load()
	res2, err := env.runBinary(ctx, testBinaryPath, "setup")
	if err != nil {
		t.Fatalf("second setup failed: %v\nstdout: %s\nstderr: %s", err, res2.Stdout, res2.Stderr)
	}
	if fix.hits.Load() != hitsBefore {
		t.Fatalf("second setup made unexpected HTTP calls: before=%d after=%d", hitsBefore, fix.hits.Load())
	}
	if !strings.Contains(res2.Stdout, "(ready)") {
		t.Fatalf("second setup stdout = %q, want (ready)", res2.Stdout)
	}
}

func TestE2ESetupRejectsSHA256Mismatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	fix := newSetupFixture(t, setupFixtureOptions{badFFmpegSHA: true})
	env := newIsolatedSetupEnv(t, fix.server.URL+"/cft", fix.server.URL+"/ffmpeg")

	res, err := env.runBinary(ctx, testBinaryPath, "setup", "--ffmpeg")
	if err == nil {
		t.Fatalf("setup --ffmpeg with bad sha256 unexpectedly succeeded:\nstdout=%s\nstderr=%s", res.Stdout, res.Stderr)
	}
	if !strings.Contains(res.Stderr, "checksum mismatch") {
		t.Fatalf("stderr = %q, want checksum mismatch", res.Stderr)
	}

	ffmpegDir := filepath.Join(env.dataHome, "termcast-browser", "ffmpeg")
	entries, readErr := os.ReadDir(ffmpegDir)
	if readErr == nil && len(entries) != 0 {
		t.Fatalf("expected empty ffmpeg dir after mismatch, found %d entries", len(entries))
	}
}

func TestE2ESetupCtrlCCancelsAndCleansTempFiles(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	startedCh := make(chan struct{})
	releaseCh := make(chan struct{})
	defer close(releaseCh)

	fix := newSetupFixture(t, setupFixtureOptions{
		stallOnAsset: true,
		startedCh:    startedCh,
		releaseCh:    releaseCh,
	})
	env := newIsolatedSetupEnv(t, fix.server.URL+"/cft", fix.server.URL+"/ffmpeg")

	cmd := exec.CommandContext(ctx, testBinaryPath, "setup", "--ffmpeg")
	cmd.Env = env.env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start(setup --ffmpeg) error = %v", err)
	}

	select {
	case <-startedCh:
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("download did not start in time")
	}

	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatalf("Signal(SIGINT) error = %v", err)
	}

	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	select {
	case <-waitDone:
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("setup did not exit promptly after SIGINT")
	}

	ffmpegDir := filepath.Join(env.dataHome, "termcast-browser", "ffmpeg")
	entries, readErr := os.ReadDir(ffmpegDir)
	if readErr == nil && len(entries) != 0 {
		t.Fatalf("expected zero leftover files after SIGINT, found %d entries", len(entries))
	}
}

func TestE2ENoAutoInstallRefusesDownload(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	fix := newSetupFixture(t, setupFixtureOptions{})
	env := newIsolatedSetupEnv(t, fix.server.URL+"/cft", fix.server.URL+"/ffmpeg")

	res, err := env.runBinary(ctx, testBinaryPath, "setup", "--no-auto-install")
	if err == nil {
		t.Fatalf("setup --no-auto-install unexpectedly succeeded: %s", res.Stdout)
	}
	if !strings.Contains(res.Stderr, "--no-auto-install") {
		t.Fatalf("stderr = %q, want --no-auto-install hint", res.Stderr)
	}

	sockPath := filepath.Join(env.runtimeDir, "no-auto.sock")
	res2, err := env.runBinary(ctx, testBinaryPath, "connect", "--socket", sockPath, "--no-auto-install")
	if err == nil {
		t.Fatalf("connect --no-auto-install unexpectedly succeeded: %s", res2.Stdout)
	}
	if !strings.Contains(res2.Stderr, "--no-auto-install") {
		t.Fatalf("connect stderr = %q, want --no-auto-install hint", res2.Stderr)
	}
	if fix.hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests with --no-auto-install, got %d", fix.hits.Load())
	}
}

func TestE2EConnectForegroundBootstrapStreamsPreCanvasProgress(t *testing.T) {
	realChrome, err := chrome.DiscoverBinary()
	if err != nil {
		t.Fatalf("DiscoverBinary() error = %v", err)
	}
	realFFmpeg, err := media.DiscoverFFmpeg()
	if err != nil {
		t.Fatalf("DiscoverFFmpeg() error = %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()

	chromeScript := fmt.Sprintf("#!/bin/sh\nexec %q \"$@\"\n", realChrome)
	if strings.Contains(filepath.Base(realChrome), "headless") {
		chromeScript = fmt.Sprintf(`#!/bin/sh
for a in "$@"; do
  shift
  case "$a" in
    --headless=new) set -- "$@" --headless ;;
    *) set -- "$@" "$a" ;;
  esac
done
exec %q "$@"
`, realChrome)
	}

	fix := newSetupFixture(t, setupFixtureOptions{
		chromeScript: chromeScript,
		ffmpegScript: fmt.Sprintf("#!/bin/sh\nexec %q \"$@\"\n", realFFmpeg),
		chunkDelay:   40 * time.Millisecond,
	})
	env := newIsolatedSetupEnv(t, fix.server.URL+"/cft", fix.server.URL+"/ffmpeg")
	remoteDataHome := filepath.Join(env.root, "remote-xdg-data")
	sockPath := filepath.Join(env.runtimeDir, "remote-bootstrap.sock")
	sshShim := writeRemoteEnvSSHShim(t, env.root, remoteDataHome)

	h := &Harness{SocketPath: sockPath}
	t.Cleanup(h.StopDaemon)

	proc, err := StartPTY(ctx, PTYConfig{
		Command: testBinaryPath,
		Args: []string{
			"attach",
			"--ssh-bin", sshShim,
			"--remote-bin", testBinaryPath,
			"--socket", sockPath,
			"remote-bootstrap-host",
		},
		Env:  env.env,
		Size: pty.Winsize{Cols: 80, Rows: 24, X: 640, Y: 384},
	})
	if err != nil {
		t.Fatalf("StartPTY(attach) error = %v", err)
	}
	defer proc.Close()

	_ = NewVirtualKittyTerminal(proc, VirtualKittyConfig{SupportSHM: true, SupportFile: true})

	if !waitUntil(30*time.Second, func() bool {
		return strings.Contains(proc.Output(), "\x1b[?1049h")
	}) {
		t.Fatalf("attach never entered Alt Screen after bootstrap; output=%q", proc.Output())
	}

	rawOut := proc.Output()
	altIdx := strings.Index(rawOut, "\x1b[?1049h")
	preCanvas := rawOut[:altIdx]
	for _, want := range []string{"Chrome for Testing", "static ffmpeg", "100%"} {
		if !strings.Contains(preCanvas, want) {
			t.Fatalf("pre-canvas output missing %q:\n%q", want, preCanvas)
		}
	}

	if _, err := proc.Write([]byte{0x11}); err != nil {
		t.Fatalf("send Ctrl+Q error = %v", err)
	}
	waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
	defer waitCancel()
	if err := proc.Wait(waitCtx); err != nil {
		t.Fatalf("attach did not exit cleanly on Ctrl+Q: %v", err)
	}
	if h.DaemonPID() <= 0 {
		t.Fatal("autostarted Host Daemon should remain alive after Viewer disconnects")
	}
}

func TestE2EDoctorReportsMissingSharedLibsWithoutInvokingSudo(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	fix := newSetupFixture(t, setupFixtureOptions{})
	env := newIsolatedSetupEnv(t, fix.server.URL+"/cft", fix.server.URL+"/ffmpeg")

	// Install fake browser + ffmpeg via setup first.
	if res, err := env.runBinary(ctx, testBinaryPath, "setup"); err != nil {
		t.Fatalf("setup failed: %v\nstderr=%s", err, res.Stderr)
	}

	sudoMarker := filepath.Join(env.root, "sudo-called")
	sudoTrap := fmt.Sprintf("#!/bin/sh\necho called > %q\nexit 99\n", sudoMarker)
	if err := os.WriteFile(filepath.Join(env.binDir, "sudo"), []byte(sudoTrap), 0o755); err != nil {
		t.Fatalf("write sudo trap error = %v", err)
	}

	fakeLdd := "#!/bin/sh\necho '\tlibnss3.so => not found'\necho '\tlibgbm.so.1 => not found'\n"
	if err := os.WriteFile(filepath.Join(env.binDir, "ldd"), []byte(fakeLdd), 0o755); err != nil {
		t.Fatalf("write fake ldd error = %v", err)
	}

	res, err := env.runBinary(ctx, testBinaryPath, "doctor")
	if err != nil {
		t.Fatalf("doctor failed: %v\nstderr=%s", err, res.Stderr)
	}
	for _, want := range []string{"[OK] Browser:", "libnss3.so", "libgbm.so.1", "Hint:", "[OK] FFmpeg:", "Terminal:"} {
		if !strings.Contains(res.Stdout, want) {
			t.Fatalf("doctor stdout missing %q:\n%s", want, res.Stdout)
		}
	}
	if _, statErr := os.Stat(sudoMarker); statErr == nil {
		t.Fatal("doctor unexpectedly invoked sudo")
	}
}

func assertNoHiddenTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s) error = %v", dir, err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			t.Fatalf("found leftover temp file %q in %s", e.Name(), dir)
		}
	}
}
