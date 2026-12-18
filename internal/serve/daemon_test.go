package serve

import (
	"context"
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

	select {
	case <-srv.Ready():
	case err := <-done:
		t.Fatalf("Serve() exited before ready: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for IPCServer.Ready()")
	}

	dupSrv := NewIPCServer(sockPath)
	if err := dupSrv.Serve(ctx, func(_ context.Context, _ net.Conn) error { return nil }); err == nil {
		t.Fatal("second IPCServer.Serve() on active socket succeeded, want error")
	}

	conn, err := DialSocket(ctx, sockPath)
	if err != nil {
		t.Fatalf("DialSocket() error = %v", err)
	}
	buf := make([]byte, 2)
	if _, err := conn.Read(buf); err != nil {
		t.Fatalf("conn.Read() error = %v", err)
	}
	_ = conn.Close()
	if string(buf) != "ok" {
		t.Fatalf("read %q, want %q", string(buf), "ok")
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Serve() shutdown error = %v", err)
	}
}

func TestDaemonSessionPreemptionAndSurvivalAfterDisconnect(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "d.sock")
	var sessionCount int
	var mu sync.Mutex

	daemon, err := NewDaemon(DaemonConfig{
		SocketPath: sockPath,
		OnSession: func(sessCtx context.Context, vs *ViewingSession) error {
			mu.Lock()
			sessionCount++
			id := sessionCount
			mu.Unlock()

			if err := vs.Session.SendControl(sessCtx, protocol.ControlMessage{
				Type: protocol.MessageTypeWorkspaceState,
				WorkspaceState: &protocol.WorkspaceState{
					FocusedPageID: pageIDForSession(id),
				},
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
		t.Fatal("timed out waiting for Daemon.Ready()")
	}

	sess1, hello1 := dialAndHandshake(t, ctx, sockPath)
	if hello1.Codec != "h264" {
		t.Fatalf("viewer 1 codec = %q, want h264", hello1.Codec)
	}
	state1, err := sess1.RecvControl(ctx)
	if err != nil || state1.WorkspaceState == nil || state1.WorkspaceState.FocusedPageID != "session-1" {
		t.Fatalf("viewer 1 initial state = %+v, err = %v", state1, err)
	}

	// Viewer 2 connects and smoothly preempts Viewer 1.
	sess2, _ := dialAndHandshake(t, ctx, sockPath)
	state2, err := sess2.RecvControl(ctx)
	if err != nil || state2.WorkspaceState == nil || state2.WorkspaceState.FocusedPageID != "session-2" {
		t.Fatalf("viewer 2 initial state = %+v, err = %v", state2, err)
	}

	// Viewer 1 must observe closed session promptly.
	readCtx, readCancel := context.WithTimeout(ctx, 2*time.Second)
	_, err = sess1.RecvControl(readCtx)
	readCancel()
	if err == nil {
		t.Fatal("viewer 1 RecvControl() succeeded after preemption, want error")
	}
	_ = sess1.Close()

	// Viewer 2 disconnects; Host Daemon stays healthy for Viewer 3.
	if err := sess2.Close(); err != nil {
		t.Fatalf("sess2.Close() error = %v", err)
	}

	sess3, _ := dialAndHandshake(t, ctx, sockPath)
	defer sess3.Close()
	state3, err := sess3.RecvControl(ctx)
	if err != nil || state3.WorkspaceState == nil || state3.WorkspaceState.FocusedPageID != "session-3" {
		t.Fatalf("viewer 3 initial state = %+v, err = %v", state3, err)
	}

	echoReq := protocol.ControlMessage{
		Type:   protocol.MessageTypeResize,
		Resize: &protocol.ResizeEvent{Width: 800, Height: 600},
	}
	if err := sess3.SendControl(ctx, echoReq); err != nil {
		t.Fatalf("viewer 3 SendControl() error = %v", err)
	}
	echoResp, err := sess3.RecvControl(ctx)
	if err != nil || echoResp.Resize == nil || echoResp.Resize.Width != 800 {
		t.Fatalf("viewer 3 echo = %+v, err = %v", echoResp, err)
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

func pageIDForSession(id int) string {
	return "session-" + string(rune('0'+id))
}
