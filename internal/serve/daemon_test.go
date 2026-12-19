package serve

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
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

func TestDaemonStreamsRealBrowserVideoToSession(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome + ffmpeg daemon test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	pageSrv := startSolidColorPage(t, "#20c840")
	sockPath := filepath.Join(t.TempDir(), "browser.sock")
	startBrowserDaemon(t, ctx, DaemonConfig{
		SocketPath:    sockPath,
		UserDataDir:   filepath.Join(t.TempDir(), "profile"),
		InitialURL:    pageSrv.URL,
		InitialWidth:  320,
		InitialHeight: 240,
	})

	sess, hello := dialAndHandshake(t, ctx, sockPath)
	defer sess.Close()
	assertNonEmptyFocusedPage(t, ctx, sess)
	waitForGreenVideoFrame(t, ctx, sess, hello.Codec)
}

func TestDaemonExternalCDPURLAttachesAndPreservesBrowser(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome external cdp-url daemon test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	pageSrv := startSolidColorPage(t, "#20c840")
	external := chrome.NewProcess(chrome.ProcessConfig{
		UserDataDir:   filepath.Join(t.TempDir(), "external-profile"),
		InitialURL:    pageSrv.URL,
		InitialWidth:  320,
		InitialHeight: 240,
	})
	t.Cleanup(func() { _ = external.Close() })
	if err := external.Start(ctx); err != nil {
		t.Fatalf("external.Start() error = %v", err)
	}
	externalPID := external.PID()

	sockPath := filepath.Join(t.TempDir(), "external.sock")
	stopDaemon := startBrowserDaemon(t, ctx, DaemonConfig{
		SocketPath:     sockPath,
		ExternalCDPURL: external.BrowserWSURL(),
	})

	sess, hello := dialAndHandshake(t, ctx, sockPath)
	assertNonEmptyFocusedPage(t, ctx, sess)
	waitForGreenVideoFrame(t, ctx, sess, hello.Codec)
	_ = sess.Close()

	stopDaemon()
	if err := syscall.Kill(externalPID, 0); err != nil {
		t.Fatalf("external browser pid %d was killed when Host Daemon stopped: %v", externalPID, err)
	}
}

func startSolidColorPage(t *testing.T, hexColor string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprintf(w, `<!doctype html><html><body style="margin:0;background:%s;"></body></html>`, hexColor)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func startBrowserDaemon(t *testing.T, ctx context.Context, cfg DaemonConfig) func() {
	t.Helper()
	daemon, err := NewDaemon(cfg)
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}

	runCtx, runCancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- daemon.Run(runCtx) }()

	stop := sync.OnceFunc(func() {
		runCancel()
		<-done
	})
	t.Cleanup(stop)
	waitReady(t, daemon.Ready(), done)
	return stop
}

func assertNonEmptyFocusedPage(t *testing.T, ctx context.Context, sess transport.Session) {
	t.Helper()
	state, err := sess.RecvControl(ctx)
	if err != nil || state.WorkspaceState == nil || state.WorkspaceState.FocusedPageID == "" {
		t.Fatalf("initial WorkspaceState = %+v, err = %v", state, err)
	}
}

func waitForGreenVideoFrame(t *testing.T, ctx context.Context, sess transport.Session, codec string) {
	t.Helper()
	dec, err := media.NewFFmpegDecoder(media.DecoderConfig{Codec: media.Codec(codec)})
	if err != nil {
		t.Fatalf("NewFFmpegDecoder() error = %v", err)
	}
	defer dec.Close()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		pkt, err := sess.RecvVideo(ctx)
		if err != nil {
			t.Fatalf("RecvVideo() error = %v", err)
		}
		frame, err := dec.Decode(&media.EncodedPacket{
			Codec:     media.Codec(pkt.Codec),
			Data:      pkt.Data,
			Timestamp: pkt.Timestamp,
			KeyFrame:  pkt.KeyFrame,
		})
		if err != nil {
			t.Fatalf("Decode() error = %v", err)
		}
		idx := ((frame.Height/2)*frame.Width + (frame.Width / 2)) * 4
		if frame.Data[idx] < 80 && frame.Data[idx+1] > 150 && frame.Data[idx+2] < 100 {
			return
		}
	}
	t.Fatal("timed out waiting for green page video frame from Host Daemon")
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
