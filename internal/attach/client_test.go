package attach_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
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

	env := newAttachTestEnv(t, ctx)
	startTestDaemon(t, ctx, env.sockPath)

	client1 := env.connectClient(t, ctx, media.CodecH264)
	assertInitialStateAndVideo(t, ctx, client1, "page-1", "h264", 1)
	assertMouseEcho(t, ctx, client1, 120, 80)

	client2 := env.connectClient(t, ctx, media.CodecVP8)
	assertInitialStateAndVideo(t, ctx, client2, "page-2", "vp8", 2)
	assertClientPreempted(t, ctx, client1)
	_ = client1.Close()

	if err := client2.Close(); err != nil {
		t.Fatalf("client2.Close() error = %v", err)
	}

	client3 := env.connectClient(t, ctx, media.CodecH264)
	assertInitialStateAndVideo(t, ctx, client3, "page-3", "h264", 3)
}

func TestAttachAutostartsRemoteHostDaemon(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess build test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	env := newAttachTestEnv(t, ctx)
	t.Cleanup(func() { killDaemonAtSocket(env.sockPath) })

	client := env.connectClient(t, ctx, media.CodecH264)
	state, err := client.Session().RecvControl(ctx)
	if err != nil || state.Type != protocol.MessageTypeWorkspaceState {
		t.Fatalf("initial WorkspaceState = %+v, err = %v", state, err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("client.Close() error = %v", err)
	}

	client2 := env.connectClient(t, ctx, media.CodecVP8)
	if _, err := client2.Session().RecvControl(ctx); err != nil {
		t.Fatalf("reconnect RecvControl() error = %v", err)
	}
}

type attachTestEnv struct {
	binPath   string
	sshHelper string
	sockPath  string
}

func newAttachTestEnv(t *testing.T, ctx context.Context) attachTestEnv {
	t.Helper()
	dir := t.TempDir()
	return attachTestEnv{
		binPath:   buildTermcastBinary(t, ctx, dir),
		sshHelper: writeLocalSSHHelper(t, dir),
		sockPath:  filepath.Join(dir, "d.sock"),
	}
}

func (e attachTestEnv) connectClient(t *testing.T, ctx context.Context, codec media.Codec) *attach.Client {
	t.Helper()
	client := attach.NewClient(attach.Config{
		Host:       "local-test-host",
		SSHBin:     e.sshHelper,
		RemoteBin:  e.binPath,
		SocketPath: e.sockPath,
		Codec:      codec,
		Viewport:   protocol.Viewport{Width: 1280, Height: 720, DeviceScaleFactor: 2},
	})
	t.Cleanup(func() { _ = client.Close() })

	hello, err := client.Connect(ctx)
	if err != nil {
		t.Fatalf("client.Connect() error = %v", err)
	}
	if hello.Version != protocol.Version || hello.Codec != string(codec) {
		t.Fatalf("ServerHello = %+v, want version=%d codec=%s", hello, protocol.Version, codec)
	}
	return client
}

func startTestDaemon(t *testing.T, ctx context.Context, sockPath string) {
	t.Helper()
	var mu sync.Mutex
	var count int

	daemon, err := serve.NewDaemon(serve.DaemonConfig{
		SocketPath: sockPath,
		OnSession: func(sessCtx context.Context, vs *serve.ViewingSession) error {
			mu.Lock()
			count++
			num := count
			mu.Unlock()
			return serveTestSession(sessCtx, vs, num)
		},
	})
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- daemon.Run(runCtx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	select {
	case <-daemon.Ready():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Host Daemon")
	}
}

func serveTestSession(ctx context.Context, vs *serve.ViewingSession, num int) error {
	if err := vs.Session.SendControl(ctx, protocol.ControlMessage{
		Type:           protocol.MessageTypeWorkspaceState,
		WorkspaceState: &protocol.WorkspaceState{FocusedPageID: fmt.Sprintf("page-%d", num)},
	}); err != nil {
		return err
	}
	if err := vs.Session.SendVideo(ctx, transport.VideoPacket{
		Codec:     vs.ServerHello.Codec,
		Data:      []byte{0x00, 0x00, 0x00, 0x01, byte(num)},
		Timestamp: time.Duration(num) * 16 * time.Millisecond,
		KeyFrame:  true,
	}); err != nil {
		return err
	}
	for {
		msg, err := vs.Session.RecvControl(ctx)
		if err != nil {
			return err
		}
		if err := vs.Session.SendControl(ctx, msg); err != nil {
			return err
		}
	}
}

func assertInitialStateAndVideo(t *testing.T, ctx context.Context, client *attach.Client, pageID, codec string, seq byte) {
	t.Helper()
	state, err := client.Session().RecvControl(ctx)
	if err != nil || state.WorkspaceState == nil || state.WorkspaceState.FocusedPageID != pageID {
		t.Fatalf("WorkspaceState = %+v, err = %v, want %q", state, err, pageID)
	}

	pkt, err := client.Session().RecvVideo(ctx)
	if err != nil {
		t.Fatalf("RecvVideo() error = %v", err)
	}
	wantData := []byte{0x00, 0x00, 0x00, 0x01, seq}
	if pkt.Codec != codec || !pkt.KeyFrame || !bytes.Equal(pkt.Data, wantData) {
		t.Fatalf("VideoPacket = %+v, want codec=%s data=%x", pkt, codec, wantData)
	}
}

func assertMouseEcho(t *testing.T, ctx context.Context, client *attach.Client, x, y float64) {
	t.Helper()
	msg := protocol.ControlMessage{
		Type:  protocol.MessageTypeMouse,
		Mouse: &protocol.MouseEvent{Action: protocol.MouseDown, Button: protocol.MouseButtonLeft, X: x, Y: y},
	}
	if err := client.Session().SendControl(ctx, msg); err != nil {
		t.Fatalf("SendControl() error = %v", err)
	}
	echo, err := client.Session().RecvControl(ctx)
	if err != nil || echo.Mouse == nil || echo.Mouse.X != x || echo.Mouse.Y != y {
		t.Fatalf("echoed control = %+v, err = %v", echo, err)
	}
}

func assertClientPreempted(t *testing.T, ctx context.Context, client *attach.Client) {
	t.Helper()
	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, err := client.Session().RecvControl(readCtx); err == nil {
		t.Fatal("RecvControl() succeeded on preempted client, want error")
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
