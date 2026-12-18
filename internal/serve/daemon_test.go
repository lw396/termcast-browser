package serve

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/transport"
)

func TestIPCServerLifecycleAndStaleSocketCleanup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "d.sock")
	if err := os.WriteFile(sockPath, []byte("stale"), 0o600); err != nil {
		t.Fatalf("WriteFile(stale sock) error = %v", err)
	}

	srv := NewIPCServer(sockPath)
	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(ctx, func(_ context.Context, conn net.Conn) error {
			_, _ = conn.Write([]byte("ok"))
			return nil
		})
	}()
	waitReady(t, srv.Ready(), done)

	dupSrv := NewIPCServer(sockPath)
	if err := dupSrv.Serve(ctx, func(_ context.Context, _ net.Conn) error { return nil }); err == nil {
		t.Fatal("second IPCServer.Serve() on active socket succeeded, want error")
	}

	assertSocketReply(t, ctx, sockPath, "ok")

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Serve() shutdown error = %v", err)
	}
}

func TestDaemonSessionPreemptionAndSurvivalAfterDisconnect(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "d.sock")
	startEchoDaemon(t, ctx, sockPath)

	sess1, hello1 := dialAndHandshake(t, ctx, sockPath)
	if hello1.Codec != "h264" {
		t.Fatalf("viewer 1 codec = %q, want h264", hello1.Codec)
	}
	assertFocusedPage(t, ctx, sess1, "session-1")

	sess2, _ := dialAndHandshake(t, ctx, sockPath)
	assertFocusedPage(t, ctx, sess2, "session-2")
	assertSessionClosed(t, ctx, sess1)
	_ = sess1.Close()

	if err := sess2.Close(); err != nil {
		t.Fatalf("sess2.Close() error = %v", err)
	}

	sess3, _ := dialAndHandshake(t, ctx, sockPath)
	defer sess3.Close()
	assertFocusedPage(t, ctx, sess3, "session-3")
	assertResizeEcho(t, ctx, sess3, 800, 600)
}

func startEchoDaemon(t *testing.T, ctx context.Context, sockPath string) {
	t.Helper()
	var mu sync.Mutex
	var count int

	daemon, err := NewDaemon(DaemonConfig{
		SocketPath: sockPath,
		OnSession: func(sessCtx context.Context, vs *ViewingSession) error {
			mu.Lock()
			count++
			id := count
			mu.Unlock()

			return runEchoViewingSession(sessCtx, vs, fmt.Sprintf("session-%d", id))
		},
	})
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}

	done := make(chan error, 1)
	runCtx, cancel := context.WithCancel(ctx)
	go func() { done <- daemon.Run(runCtx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	waitReady(t, daemon.Ready(), done)
}

func runEchoViewingSession(ctx context.Context, vs *ViewingSession, pageID string) error {
	if err := vs.Session.SendControl(ctx, protocol.ControlMessage{
		Type:           protocol.MessageTypeWorkspaceState,
		WorkspaceState: &protocol.WorkspaceState{FocusedPageID: pageID},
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

func waitReady(t *testing.T, ready <-chan struct{}, done <-chan error) {
	t.Helper()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("server exited before ready: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for server ready")
	}
}

func assertSocketReply(t *testing.T, ctx context.Context, sockPath, want string) {
	t.Helper()
	conn, err := DialSocket(ctx, sockPath)
	if err != nil {
		t.Fatalf("DialSocket() error = %v", err)
	}
	defer conn.Close()

	buf := make([]byte, len(want))
	if _, err := conn.Read(buf); err != nil {
		t.Fatalf("conn.Read() error = %v", err)
	}
	if string(buf) != want {
		t.Fatalf("read %q, want %q", string(buf), want)
	}
}

func dialAndHandshake(t *testing.T, ctx context.Context, sockPath string) (*transport.StreamSession, protocol.ServerHello) {
	t.Helper()
	conn, err := DialSocket(ctx, sockPath)
	if err != nil {
		t.Fatalf("DialSocket() error = %v", err)
	}
	hello, err := transport.ClientHandshake(ctx, conn, protocol.ClientHello{
		Version: protocol.Version,
		Codecs:  []string{"h264", "vp8"},
	})
	if err != nil {
		_ = conn.Close()
		t.Fatalf("ClientHandshake() error = %v", err)
	}
	return transport.NewStreamSession(conn, conn, conn), hello
}

func assertFocusedPage(t *testing.T, ctx context.Context, sess transport.Session, want string) {
	t.Helper()
	msg, err := sess.RecvControl(ctx)
	if err != nil || msg.WorkspaceState == nil || msg.WorkspaceState.FocusedPageID != want {
		t.Fatalf("WorkspaceState = %+v, err = %v, want %q", msg, err, want)
	}
}

func assertSessionClosed(t *testing.T, ctx context.Context, sess transport.Session) {
	t.Helper()
	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, err := sess.RecvControl(readCtx); err == nil {
		t.Fatal("RecvControl() succeeded on preempted session, want error")
	}
}

func assertResizeEcho(t *testing.T, ctx context.Context, sess transport.Session, width, height int) {
	t.Helper()
	req := protocol.ControlMessage{
		Type:   protocol.MessageTypeResize,
		Resize: &protocol.ResizeEvent{Width: width, Height: height},
	}
	if err := sess.SendControl(ctx, req); err != nil {
		t.Fatalf("SendControl() error = %v", err)
	}
	resp, err := sess.RecvControl(ctx)
	if err != nil || resp.Resize == nil || resp.Resize.Width != width || resp.Resize.Height != height {
		t.Fatalf("echo = %+v, err = %v, want %dx%d", resp, err, width, height)
	}
}
