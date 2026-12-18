package serve

import (
	"context"
	"io"
	"net"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/transport"
)

func TestRunConnectNoAutostartFailsFast(t *testing.T) {
	ctx := t.Context()
	sockPath := filepath.Join(t.TempDir(), "missing.sock")

	err := RunConnect(ctx, ConnectConfig{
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

func TestRunConnectAutostartDetachedAndDoesNotHoldStdio(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess build test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	binPath := filepath.Join(tmpDir, "termcast-browser")
	buildCmd := exec.CommandContext(ctx, "go", "build", "-o", binPath, "../..")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, out)
	}

	sockPath := filepath.Join(tmpDir, "d.sock")
	var daemonPID int
	t.Cleanup(func() {
		if daemonPID == 0 {
			if c, err := DialSocket(context.Background(), sockPath); err == nil {
				daemonPID = peerPID(c)
				_ = c.Close()
			}
		}
		if daemonPID > 0 {
			_ = syscall.Kill(daemonPID, syscall.SIGTERM)
		}
	})

	// Run `connect` as a child process with pipes attached to stdin/stdout/stderr,
	// mirroring how sshd invokes `termcast-browser connect`.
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

	rw := struct {
		io.Reader
		io.Writer
	}{Reader: stdout, Writer: stdin}

	hello, err := transport.ClientHandshake(ctx, rw, protocol.ClientHello{
		Version: protocol.Version,
		Codecs:  []string{"h264"},
	})
	if err != nil {
		t.Fatalf("ClientHandshake() over autostarted connect error = %v", err)
	}
	if hello.Version != protocol.Version || hello.Codec != "h264" {
		t.Fatalf("ServerHello = %+v, want version=%d codec=h264", hello, protocol.Version)
	}

	sess := transport.NewStreamSession(stdout, stdin, nil)
	state, err := sess.RecvControl(ctx)
	if err != nil {
		t.Fatalf("RecvControl() initial workspace state error = %v", err)
	}
	if state.Type != protocol.MessageTypeWorkspaceState {
		t.Fatalf("initial control type = %q, want %q", state.Type, protocol.MessageTypeWorkspaceState)
	}

	// Simulate SSH disconnect by closing connect's stdin.
	_ = sess.Close()
	_ = stdin.Close()

	// If detached Host Daemon accidentally inherited stdout/stderr FDs,
	// stderrDone and cmd.Wait() would hang until context timeout!
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()

	select {
	case err := <-waitDone:
		if err != nil {
			t.Fatalf("connect exited with error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("connect process hung on exit (detached daemon likely held stdio FDs)")
	}

	select {
	case errOut := <-stderrDone:
		if len(errOut) > 0 {
			t.Fatalf("unexpected connect stderr: %s", errOut)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stderr pipe did not reach EOF after connect exited (detached daemon held stderr FD)")
	}

	// Detached Host Daemon must still be alive and accept a new connection.
	conn2, err := DialSocket(ctx, sockPath)
	if err != nil {
		t.Fatalf("DialSocket() after viewer disconnect error = %v", err)
	}
	defer conn2.Close()
	daemonPID = peerPID(conn2)

	hello2, err := transport.ClientHandshake(ctx, conn2, protocol.ClientHello{
		Version: protocol.Version,
		Codecs:  []string{"vp8"},
	})
	if err != nil {
		t.Fatalf("second ClientHandshake() error = %v", err)
	}
	if hello2.Codec != "vp8" {
		t.Fatalf("second ServerHello.Codec = %q, want vp8", hello2.Codec)
	}
}

func peerPID(conn net.Conn) int {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return 0
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return 0
	}
	var pid int
	_ = raw.Control(func(fd uintptr) {
		cred, err := syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
		if err == nil {
			pid = int(cred.Pid)
		}
	})
	return pid
}
