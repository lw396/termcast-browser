package serve

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/transport"
)

func TestDialOrStartDaemonConnectsExistingDaemon(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "existing.sock")
	startEchoDaemon(t, ctx, sockPath)

	conn, err := DialOrStartDaemon(ctx, ConnectConfig{
		SocketPath: sockPath,
		AutoStart:  false,
	})
	if err != nil {
		t.Fatalf("DialOrStartDaemon() error = %v", err)
	}
	defer conn.Close()

	hello, err := transport.ClientHandshake(ctx, conn, protocol.ClientHello{
		Version: protocol.Version,
		Codecs:  []string{"raw", "h264", "vp8"},
	})
	if err != nil {
		t.Fatalf("ClientHandshake() error = %v", err)
	}
	if hello.Codec != "raw" {
		t.Fatalf("ServerHello.Codec = %q, want raw", hello.Codec)
	}
}

func TestRunConnectNoAutostartFailsFast(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "missing.sock")

	err := RunConnect(t.Context(), ConnectConfig{
		SocketPath: sockPath,
		AutoStart:  false,
		Stdin:      strings.NewReader(""),
		Stdout:     io.Discard,
	})
	if err == nil {
		t.Fatal("RunConnect(AutoStart=false) error = nil, want error")
	}
	if !strings.Contains(err.Error(), "autostart disabled") {
		t.Fatalf("RunConnect(AutoStart=false) error = %q, want clear autostart-disabled message", err.Error())
	}
}

func TestRunConnectCanceledContextDoesNotAutostart(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	sockPath := filepath.Join(t.TempDir(), "canceled.sock")
	err := RunConnect(ctx, ConnectConfig{
		SocketPath: sockPath,
		AutoStart:  true,
		DaemonBin:  "/nonexistent-binary-must-not-run",
		Stdin:      strings.NewReader(""),
		Stdout:     io.Discard,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RunConnect(canceled) error = %v, want context.Canceled", err)
	}
}

func TestDialOrStartDaemonRunsBeforeAutostartOutsideStartTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "bootstrap.sock")
	ran := false
	sentinelErr := errors.New("bootstrap failed cleanly")

	_, err := DialOrStartDaemon(ctx, ConnectConfig{
		SocketPath:   sockPath,
		AutoStart:    true,
		StartTimeout: 50 * time.Millisecond,
		DaemonBin:    "/nonexistent-binary-must-not-run",
		BeforeAutostart: func(ctx context.Context) error {
			ran = true
			timer := time.NewTimer(120 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return fmt.Errorf("BeforeAutostart context expired prematurely: %w", ctx.Err())
			case <-timer.C:
				return sentinelErr
			}
		},
	})
	if !ran {
		t.Fatal("BeforeAutostart was not called")
	}
	if !errors.Is(err, sentinelErr) {
		t.Fatalf("DialOrStartDaemon() error = %v, want %v", err, sentinelErr)
	}
}

func TestDialOrStartDaemonSkipsBeforeAutostartWhenDaemonRunning(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "already-running.sock")
	startEchoDaemon(t, ctx, sockPath)

	called := false
	conn, err := DialOrStartDaemon(ctx, ConnectConfig{
		SocketPath: sockPath,
		AutoStart:  true,
		BeforeAutostart: func(ctx context.Context) error {
			called = true
			return errors.New("must not run when daemon is already alive")
		},
	})
	if err != nil {
		t.Fatalf("DialOrStartDaemon() error = %v", err)
	}
	_ = conn.Close()
	if called {
		t.Fatal("BeforeAutostart should not run when daemon is already listening")
	}
}

func TestRunConnectAutostartDetachedAndDoesNotHoldStdio(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess build test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmpDir, "xdg-data"))
	t.Setenv("TERMCAST_CDP_ADDR", "127.0.0.1:0")
	binPath := buildServeBinary(t, ctx, tmpDir)
	sockPath := filepath.Join(tmpDir, "d.sock")
	t.Cleanup(func() { killDaemonAtSocket(sockPath) })

	proc := startConnectSubprocess(t, ctx, binPath, sockPath)
	verifyHandshakeAndWorkspaceState(t, ctx, proc)
	verifyCleanDisconnectWithoutFDLeak(t, proc)
	verifyDaemonSurvivedDisconnect(t, ctx, sockPath)
}

func TestRunConnectAutostartIsolatedWhenDefaultCDPPortOccupied(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess build test in short mode")
	}

	occupyDefaultCDPPort(t)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	xdgData := filepath.Join(tmpDir, "xdg-data")
	t.Setenv("XDG_DATA_HOME", xdgData)
	t.Setenv("TERMCAST_CDP_ADDR", "127.0.0.1:0")

	binPath := buildServeBinary(t, ctx, tmpDir)
	sockPath := filepath.Join(tmpDir, "isolated.sock")
	t.Cleanup(func() { killDaemonAtSocket(sockPath) })

	proc := startConnectSubprocess(t, ctx, binPath, sockPath)
	verifyHandshakeAndWorkspaceState(t, ctx, proc)
	verifyCleanDisconnectWithoutFDLeak(t, proc)
	verifyDaemonSurvivedDisconnect(t, ctx, sockPath)

	profileDir := filepath.Join(xdgData, "termcast-browser", "profile")
	if info, err := os.Stat(profileDir); err != nil || !info.IsDir() {
		t.Fatalf("expected isolated profile dir %s to exist, err=%v", profileDir, err)
	}
}

func occupyDefaultCDPPort(t *testing.T) {
	t.Helper()
	ln, err := net.Listen("tcp", DefaultCDPProxyAddr)
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			t.Logf("%s already occupied externally", DefaultCDPProxyAddr)
			return
		}
		t.Fatalf("net.Listen(%s) unexpected error = %v", DefaultCDPProxyAddr, err)
	}
	t.Cleanup(func() { _ = ln.Close() })
}

type connectSubprocess struct {
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	stdout     io.ReadCloser
	stderrDone chan []byte
}

func buildServeBinary(t *testing.T, ctx context.Context, dir string) string {
	t.Helper()
	binPath := filepath.Join(dir, "termcast-browser")
	cmd := exec.CommandContext(ctx, "go", "build", "-o", binPath, "../..")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, out)
	}
	return binPath
}

func startConnectSubprocess(t *testing.T, ctx context.Context, binPath, sockPath string) *connectSubprocess {
	t.Helper()
	cmd := exec.CommandContext(ctx, binPath, "connect", "--socket", sockPath)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe() error = %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe() error = %v", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatalf("StderrPipe() error = %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("cmd.Start() error = %v", err)
	}

	stderrDone := make(chan []byte, 1)
	go func() {
		b, _ := io.ReadAll(stderr)
		stderrDone <- b
	}()
	return &connectSubprocess{cmd: cmd, stdin: stdin, stdout: stdout, stderrDone: stderrDone}
}

func verifyHandshakeAndWorkspaceState(t *testing.T, ctx context.Context, proc *connectSubprocess) {
	t.Helper()
	rw := nopCloseRWC{Reader: proc.stdout, Writer: proc.stdin}

	hello, err := transport.ClientHandshake(ctx, rw, protocol.ClientHello{
		Version: protocol.Version,
		Codecs:  []string{"h264"},
	})
	if err != nil {
		t.Fatalf("ClientHandshake() error = %v", err)
	}
	if hello.Version != protocol.Version || hello.Codec != "h264" {
		t.Fatalf("ServerHello = %+v, want version=%d codec=h264", hello, protocol.Version)
	}

	sess := transport.NewStreamSession(rw)
	defer sess.Close()
	state, err := sess.RecvControl(ctx)
	if err != nil || state.Type != protocol.MessageTypeWorkspaceState {
		t.Fatalf("initial control = %+v, err = %v", state, err)
	}
}

func verifyCleanDisconnectWithoutFDLeak(t *testing.T, proc *connectSubprocess) {
	t.Helper()
	_ = proc.stdin.Close()

	waitDone := make(chan error, 1)
	go func() { waitDone <- proc.cmd.Wait() }()

	select {
	case err := <-waitDone:
		if err != nil {
			t.Fatalf("connect exited with error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("connect process hung on exit (detached daemon held stdio FDs)")
	}

	select {
	case errOut := <-proc.stderrDone:
		if len(errOut) > 0 {
			t.Fatalf("unexpected connect stderr: %s", errOut)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stderr pipe did not reach EOF after connect exited")
	}
}

func verifyDaemonSurvivedDisconnect(t *testing.T, ctx context.Context, sockPath string) {
	t.Helper()
	conn, err := DialSocket(ctx, sockPath)
	if err != nil {
		t.Fatalf("DialSocket() after viewer disconnect error = %v", err)
	}
	defer conn.Close()

	hello, err := transport.ClientHandshake(ctx, conn, protocol.ClientHello{
		Version: protocol.Version,
		Codecs:  []string{"vp8"},
	})
	if err != nil {
		t.Fatalf("second ClientHandshake() error = %v", err)
	}
	if hello.Codec != "vp8" {
		t.Fatalf("second ServerHello.Codec = %q, want vp8", hello.Codec)
	}
}

type nopCloseRWC struct {
	io.Reader
	io.Writer
}

func (nopCloseRWC) Close() error { return nil }

func TestRunConnectForwardsSSHConnectionIntoClientHello(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	gotHelloCh := make(chan protocol.ClientHello, 1)
	sockPath := filepath.Join(t.TempDir(), "ssh-env.sock")
	daemon, err := NewDaemon(DaemonConfig{
		SocketPath: sockPath,
		QUICAddr:   ":0",
		OnSession: func(sessCtx context.Context, vs *ViewingSession) error {
			gotHelloCh <- vs.ClientHello
			return echoControlSession(sessCtx, vs)
		},
	})
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}
	dCtx, dCancel := context.WithCancel(ctx)
	dDone := make(chan error, 1)
	go func() { dDone <- daemon.Run(dCtx) }()
	t.Cleanup(func() { dCancel(); <-dDone })
	waitReady(t, daemon.Ready(), dDone)

	// Daemon runs with stale/empty SSH_CONNECTION; connect forwards active SSH_CONNECTION.
	t.Setenv("SSH_CONNECTION", "203.0.113.10 49152 198.51.100.77 22")

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	t.Cleanup(func() {
		_ = inW.Close()
		_ = inR.Close()
		_ = outW.Close()
		_ = outR.Close()
	})

	connectDone := make(chan error, 1)
	go func() {
		connectDone <- RunConnect(ctx, ConnectConfig{
			SocketPath: sockPath,
			AutoStart:  false,
			Stdin:      inR,
			Stdout:     outW,
		})
	}()

	rw := nopCloseRWC{Reader: outR, Writer: inW}
	serverHello, err := transport.ClientHandshake(ctx, rw, protocol.ClientHello{
		Version: protocol.Version,
		Codecs:  []string{"h264"},
		QUIC:    true,
	})
	if err != nil {
		t.Fatalf("ClientHandshake() error = %v", err)
	}

	select {
	case got := <-gotHelloCh:
		if got.SSHConnection != "203.0.113.10 49152 198.51.100.77 22" {
			t.Fatalf("ClientHello.SSHConnection = %q, want forwarded SSH_CONNECTION", got.SSHConnection)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ClientHello on daemon")
	}

	if serverHello.QUIC == nil || len(serverHello.QUIC.Addrs) == 0 {
		t.Fatalf("ServerHello.QUIC = %+v, want candidate addrs", serverHello.QUIC)
	}
	host, _, err := net.SplitHostPort(serverHello.QUIC.Addrs[0])
	if err != nil || host != "198.51.100.77" {
		t.Fatalf("ServerHello.QUIC.Addrs = %v, want forwarded SSH server IP 198.51.100.77 first", serverHello.QUIC.Addrs)
	}

	_ = inW.Close()
	select {
	case err := <-connectDone:
		if err != nil {
			t.Fatalf("RunConnect() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for RunConnect() to exit")
	}
}
