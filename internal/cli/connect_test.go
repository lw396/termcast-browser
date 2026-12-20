package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/serve"
	"github.com/lw396/termcast-browser/internal/setup"
	"github.com/lw396/termcast-browser/internal/transport"
)

func TestCLIConnectMissingSocketWithNoAutostartFailsFast(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "missing.sock")
	var stdout, stderr bytes.Buffer

	err := runWithIO(t.Context(), []string{
		"termcast-browser", "connect",
		"--socket", sockPath,
		"--no-autostart",
	}, appIO{stdin: strings.NewReader(""), stdout: &stdout, stderr: &stderr})
	if err == nil || !strings.Contains(err.Error(), "autostart disabled") {
		t.Fatalf("connect --no-autostart error = %v, want autostart disabled error", err)
	}
}

func TestCLIConnectMissingSocketRunsBeforeAutostartBootstrap(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("PATH", filepath.Join(root, "empty-bin"))
	t.Setenv("PLAYWRIGHT_BROWSERS_PATH", filepath.Join(root, "empty-pw"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg-data"))

	sockPath := filepath.Join(root, "missing.sock")
	var stdout, stderr bytes.Buffer

	err := runWithIO(t.Context(), []string{
		"termcast-browser", "connect",
		"--socket", sockPath,
		"--no-auto-install",
	}, appIO{stdin: strings.NewReader(""), stdout: &stdout, stderr: &stderr})
	if !errors.Is(err, setup.ErrAutoInstallDisabled) {
		t.Fatalf("connect --no-auto-install (missing socket) error = %v, want ErrAutoInstallDisabled", err)
	}
}

func TestCLIConnectExistingSocketChecksFFmpegWhenAutostartEnabled(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("PATH", filepath.Join(root, "empty-bin"))
	t.Setenv("PLAYWRIGHT_BROWSERS_PATH", filepath.Join(root, "empty-pw"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg-data"))

	sockPath := filepath.Join(root, "existing.sock")
	if err := os.WriteFile(sockPath, nil, 0o600); err != nil {
		t.Fatalf("WriteFile(%s) error = %v", sockPath, err)
	}

	var stdout, stderr bytes.Buffer
	err := runWithIO(t.Context(), []string{
		"termcast-browser", "connect",
		"--socket", sockPath,
		"--no-auto-install",
	}, appIO{stdin: strings.NewReader(""), stdout: &stdout, stderr: &stderr})
	if !errors.Is(err, setup.ErrAutoInstallDisabled) {
		t.Fatalf("connect --no-auto-install (existing socket without ffmpeg) error = %v, want ErrAutoInstallDisabled", err)
	}
}

func TestCLIConnectBridgesExistingDaemonSocket(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "live.sock")
	daemon, err := serve.NewDaemon(serve.DaemonConfig{
		SocketPath: sockPath,
		QUICAddr:   serve.QUICAddrOff,
		OnSession: func(sessCtx context.Context, vs *serve.ViewingSession) error {
			<-sessCtx.Done()
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}
	dCtx, dCancel := context.WithCancel(ctx)
	dDone := make(chan error, 1)
	go func() { dDone <- daemon.Run(dCtx) }()
	t.Cleanup(func() { dCancel(); <-dDone })
	<-daemon.Ready()

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	t.Cleanup(func() {
		_ = inW.Close()
		_ = inR.Close()
		_ = outW.Close()
		_ = outR.Close()
	})

	var stderr bytes.Buffer
	runDone := make(chan error, 1)
	go func() {
		runDone <- runWithIO(ctx, []string{
			"termcast-browser", "connect",
			"--socket", sockPath,
			"--no-autostart",
		}, appIO{stdin: inR, stdout: outW, stderr: &stderr})
	}()

	rw := struct {
		io.Reader
		io.Writer
	}{Reader: outR, Writer: inW}
	hello, err := transport.ClientHandshake(ctx, rw, protocol.ClientHello{
		Version: protocol.Version,
		Codecs:  []string{"raw"},
	})
	if err != nil {
		t.Fatalf("ClientHandshake() error = %v", err)
	}
	if hello.Codec != "raw" {
		t.Fatalf("ServerHello.Codec = %q, want raw", hello.Codec)
	}

	_ = inW.Close()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("connect run error = %v (stderr=%s)", err, stderr.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for connect to exit")
	}
}
