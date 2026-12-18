package attach_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/attach"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/serve"
	"github.com/lw396/termcast-browser/internal/transport"
)

func TestAttachEndToEndWithSSHBinSeam(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess build test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	binPath := buildTermcastBinary(t, ctx, tmpDir)
	sshHelper := writeLocalSSHHelper(t, tmpDir)
	sockPath := filepath.Join(tmpDir, "d.sock")

	var mu sync.Mutex
	var activeCount int
	daemon, err := serve.NewDaemon(serve.DaemonConfig{
		SocketPath: sockPath,
		OnSession: func(sessCtx context.Context, vs *serve.ViewingSession) error {
			mu.Lock()
			activeCount++
			num := activeCount
			mu.Unlock()

			if err := vs.Session.SendControl(sessCtx, protocol.ControlMessage{
				Type: protocol.MessageTypeWorkspaceState,
				WorkspaceState: &protocol.WorkspaceState{
					FocusedPageID: fmt.Sprintf("page-%d", num),
				},
			}); err != nil {
				return err
			}
			if err := vs.Session.SendVideo(sessCtx, transport.VideoPacket{
				Codec:     vs.ServerHello.Codec,
				Data:      []byte{0x00, 0x00, 0x00, 0x01, byte(num)},
				Timestamp: time.Duration(num) * 16 * time.Millisecond,
				KeyFrame:  true,
			}); err != nil {
				return err
			}

			for {
				msg, err := vs.Session.RecvControl(sessCtx)
				if err != nil {
					return err
				}
				if err := vs.Session.SendControl(sessCtx, msg); err != nil {
					return err
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}

	daemonDone := make(chan error, 1)
	go func() {
		daemonDone <- daemon.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-daemonDone
	})

	select {
	case <-daemon.Ready():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Host Daemon")
	}

	client1 := attach.NewClient(attach.Config{
		Host:       "local-test-host",
		SSHBin:     sshHelper,
		RemoteBin:  binPath,
		SocketPath: sockPath,
		Codec:      media.CodecH264,
		Viewport:   protocol.Viewport{Width: 1280, Height: 720, DeviceScaleFactor: 2},
	})
	t.Cleanup(func() { _ = client1.Close() })

	hello1, err := client1.Connect(ctx)
	if err != nil {
		t.Fatalf("client1.Connect() error = %v", err)
	}
	if hello1.Version != protocol.Version || hello1.Codec != "h264" {
		t.Fatalf("client1 ServerHello = %+v, want version=%d codec=h264", hello1, protocol.Version)
	}

	state1, err := client1.Session().RecvControl(ctx)
	if err != nil || state1.WorkspaceState == nil || state1.WorkspaceState.FocusedPageID != "page-1" {
		t.Fatalf("client1 initial WorkspaceState = %+v, err = %v", state1, err)
	}

	pkt1, err := client1.Session().RecvVideo(ctx)
	if err != nil {
		t.Fatalf("client1 RecvVideo() error = %v", err)
	}
	if pkt1.Codec != "h264" || !pkt1.KeyFrame || !bytes.Equal(pkt1.Data, []byte{0x00, 0x00, 0x00, 0x01, 1}) {
		t.Fatalf("client1 VideoPacket = %+v, unexpected payload", pkt1)
	}

	mouseMsg := protocol.ControlMessage{
		Type:  protocol.MessageTypeMouse,
		Mouse: &protocol.MouseEvent{Action: protocol.MouseDown, Button: protocol.MouseButtonLeft, X: 120, Y: 80},
	}
	if err := client1.Session().SendControl(ctx, mouseMsg); err != nil {
		t.Fatalf("client1 SendControl() error = %v", err)
	}
	echo1, err := client1.Session().RecvControl(ctx)
	if err != nil || echo1.Mouse == nil || echo1.Mouse.X != 120 || echo1.Mouse.Y != 80 {
		t.Fatalf("client1 echoed control = %+v, err = %v", echo1, err)
	}

	// Second Viewer attaches and smoothly replaces the first Viewing Session.
	client2 := attach.NewClient(attach.Config{
		Host:       "local-test-host",
		SSHBin:     sshHelper,
		RemoteBin:  binPath,
		SocketPath: sockPath,
		Codec:      media.CodecVP8,
	})
	t.Cleanup(func() { _ = client2.Close() })

	hello2, err := client2.Connect(ctx)
	if err != nil {
		t.Fatalf("client2.Connect() error = %v", err)
	}
	if hello2.Codec != "vp8" {
		t.Fatalf("client2 ServerHello.Codec = %q, want vp8", hello2.Codec)
	}

	state2, err := client2.Session().RecvControl(ctx)
	if err != nil || state2.WorkspaceState == nil || state2.WorkspaceState.FocusedPageID != "page-2" {
		t.Fatalf("client2 initial WorkspaceState = %+v, err = %v", state2, err)
	}

	readCtx, readCancel := context.WithTimeout(ctx, 2*time.Second)
	_, err = client1.Session().RecvControl(readCtx)
	readCancel()
	if err == nil {
		t.Fatal("client1 RecvControl() succeeded after preemption, want error")
	}
	_ = client1.Close()

	// Closing client2 leaves Host Daemon healthy for client3.
	if err := client2.Close(); err != nil {
		t.Fatalf("client2.Close() error = %v", err)
	}

	client3 := attach.NewClient(attach.Config{
		Host:       "local-test-host",
		SSHBin:     sshHelper,
		RemoteBin:  binPath,
		SocketPath: sockPath,
	})
	defer client3.Close()

	if _, err := client3.Connect(ctx); err != nil {
		t.Fatalf("client3.Connect() after previous disconnect error = %v", err)
	}
	state3, err := client3.Session().RecvControl(ctx)
	if err != nil || state3.WorkspaceState == nil || state3.WorkspaceState.FocusedPageID != "page-3" {
		t.Fatalf("client3 initial WorkspaceState = %+v, err = %v", state3, err)
	}
}

func TestAttachAutostartsRemoteHostDaemon(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess build test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	binPath := buildTermcastBinary(t, ctx, tmpDir)
	sshHelper := writeLocalSSHHelper(t, tmpDir)
	sockPath := filepath.Join(tmpDir, "auto.sock")

	t.Cleanup(func() {
		killDaemonAtSocket(sockPath)
	})

	client := attach.NewClient(attach.Config{
		Host:       "auto-host",
		SSHBin:     sshHelper,
		RemoteBin:  binPath,
		SocketPath: sockPath,
		Codec:      media.CodecH264,
	})

	hello, err := client.Connect(ctx)
	if err != nil {
		t.Fatalf("client.Connect() with autostart error = %v", err)
	}
	if hello.Version != protocol.Version || hello.Codec != "h264" {
		t.Fatalf("ServerHello = %+v, want version=%d codec=h264", hello, protocol.Version)
	}

	state, err := client.Session().RecvControl(ctx)
	if err != nil || state.Type != protocol.MessageTypeWorkspaceState {
		t.Fatalf("initial WorkspaceState = %+v, err = %v", state, err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("client.Close() error = %v", err)
	}

	// Host Daemon must survive after Viewer disconnects.
	client2 := attach.NewClient(attach.Config{
		Host:       "auto-host",
		SSHBin:     sshHelper,
		RemoteBin:  binPath,
		SocketPath: sockPath,
	})
	defer client2.Close()

	if _, err := client2.Connect(ctx); err != nil {
		t.Fatalf("reconnect after autostart disconnect error = %v", err)
	}
}

func buildTermcastBinary(t *testing.T, ctx context.Context, dir string) string {
	t.Helper()
	binPath := filepath.Join(dir, "termcast-browser")
	cmd := exec.CommandContext(ctx, "go", "build", "-o", binPath, "../..")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, out)
	}
	return binPath
}

func writeLocalSSHHelper(t *testing.T, dir string) string {
	t.Helper()
	helperPath := filepath.Join(dir, "local-ssh.sh")
	// Skips ssh flags up to "-- <host>" and execs the remaining remote command locally.
	script := `#!/bin/sh
while [ "$#" -gt 0 ]; do
	if [ "$1" = "--" ]; then
		shift
		shift
		break
	fi
	shift
done
exec "$@"
`
	if err := os.WriteFile(helperPath, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile(local-ssh.sh) error = %v", err)
	}
	return helperPath
}

func killDaemonAtSocket(sockPath string) {
	conn, err := serve.DialSocket(context.Background(), sockPath)
	if err != nil {
		return
	}
	defer conn.Close()

	raw, ok := conn.(syscall.Conn)
	if !ok {
		return
	}
	sc, err := raw.SyscallConn()
	if err != nil {
		return
	}
	var pid int
	_ = sc.Control(func(fd uintptr) {
		cred, err := syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
		if err == nil {
			pid = int(cred.Pid)
		}
	})
	if pid > 0 {
		_ = syscall.Kill(pid, syscall.SIGTERM)
	}
}
