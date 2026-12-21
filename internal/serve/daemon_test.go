package serve

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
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
		done <- srv.Serve(ctx, func(_ context.Context, conn net.Conn) {
			_, _ = conn.Write([]byte("ok"))
		})
	}()
	waitReady(t, srv.Ready(), done)

	dupSrv := NewIPCServer(sockPath)
	if err := dupSrv.Serve(ctx, func(_ context.Context, _ net.Conn) {}); err == nil {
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
	assertSessionPreempted(t, ctx, sess1)
	_ = sess1.Close()

	if err := sess2.Close(); err != nil {
		t.Fatalf("sess2.Close() error = %v", err)
	}

	sess3, _ := dialAndHandshake(t, ctx, sockPath)
	defer sess3.Close()
	assertFocusedPage(t, ctx, sess3, "session-3")
	assertResizeEcho(t, ctx, sess3, protocol.ResizeEvent{Width: 800, Height: 600})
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
		CDPProxyAddr:  "127.0.0.1:0",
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
		CDPProxyAddr:   "127.0.0.1:0",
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

func TestDaemonCDPProxyExposesIsolatedAgentSpaceAndTracksBrowserRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome daemon CDP proxy test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	pageSrv := startSolidColorPage(t, "#2040e0")
	userDataDir := filepath.Join(t.TempDir(), "profile")
	daemon := startRealBrowserDaemonWithProfile(t, ctx, DaemonConfig{
		SocketPath:    filepath.Join(t.TempDir(), "proxy.sock"),
		CDPProxyAddr:  "127.0.0.1:0",
		UserDataDir:   userDataDir,
		InitialURL:    pageSrv.URL,
		InitialWidth:  320,
		InitialHeight: 240,
	})

	proxyBase := "http://" + daemon.CDPProxyAddr()
	ws1, _ := fetchProxyJSONMap(t, proxyBase+"/json/version")["webSocketDebuggerUrl"].(string)
	if !strings.HasPrefix(ws1, "ws://"+daemon.CDPProxyAddr()+"/devtools/browser/") {
		t.Fatalf("initial /json/version ws = %q, want proxy prefix", ws1)
	}
	if list := fetchProxyJSONList(t, proxyBase+"/json/list"); countPageTargets(list) != 0 {
		t.Fatalf("initial /json/list exposed User Space pages: %v", list)
	}

	chromePID := daemon.browser.PID()
	if chromePID <= 0 {
		t.Fatalf("daemon.browser.PID() = %d, want > 0", chromePID)
	}
	if err := syscall.Kill(chromePID, syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL chrome pid %d: %v", chromePID, err)
	}
	waitForProxyWSChange(t, proxyBase+"/json/version", ws1)
}

func TestNewDaemonRejectsUnsupportedCodec(t *testing.T) {
	if _, err := NewDaemon(DaemonConfig{Codec: media.Codec("invalid")}); err == nil {
		t.Fatal("NewDaemon(invalid codec) error = nil, want error")
	}
}

func startRealBrowserDaemonWithProfile(t *testing.T, ctx context.Context, cfg DaemonConfig) *Daemon {
	t.Helper()
	daemon, err := NewDaemon(cfg)
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}
	runCtx, runCancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- daemon.Run(runCtx) }()
	t.Cleanup(func() { runCancel(); <-done })
	waitReady(t, daemon.Ready(), done)
	return daemon
}

func waitForProxyWSChange(t *testing.T, versionURL, oldWS string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if version2, ok := tryFetchProxyJSONMap(versionURL); ok {
			if ws2, _ := version2["webSocketDebuggerUrl"].(string); ws2 != "" && ws2 != oldWS {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("CDP proxy did not switch to restarted Chrome upstream (still %q)", oldWS)
}

func fetchProxyJSONMap(t *testing.T, targetURL string) map[string]any {
	t.Helper()
	m, ok := tryFetchProxyJSONMap(targetURL)
	if !ok {
		t.Fatalf("GET %s failed", targetURL)
	}
	return m
}

func tryFetchProxyJSONMap(targetURL string) (map[string]any, bool) {
	resp, err := http.Get(targetURL)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, false
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, false
	}
	return m, true
}

func fetchProxyJSONList(t *testing.T, targetURL string) []map[string]any {
	t.Helper()
	resp, err := http.Get(targetURL)
	if err != nil {
		t.Fatalf("GET %s error = %v", targetURL, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s error = %v", targetURL, err)
	}
	var list []map[string]any
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatalf("decode %s error = %v", targetURL, err)
	}
	return list
}

func countPageTargets(list []map[string]any) int {
	n := 0
	for _, item := range list {
		if typ, _ := item["type"].(string); typ == "" || typ == "page" {
			n++
		}
	}
	return n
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
	return transport.NewStreamSession(conn), hello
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
	msg, err := sess.RecvControl(readCtx)
	if err == nil {
		t.Fatalf("RecvControl() = %+v on closed session, want error", msg)
	}
}

func assertSessionPreempted(t *testing.T, ctx context.Context, sess transport.Session) {
	t.Helper()
	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	msg, err := sess.RecvControl(readCtx)
	if err != nil {
		t.Fatalf("RecvControl() on preempted session error = %v, want %q", err, protocol.MessageTypeSessionPreempted)
	}
	if msg.Type != protocol.MessageTypeSessionPreempted {
		t.Fatalf("RecvControl() on preempted session = %q, want %q", msg.Type, protocol.MessageTypeSessionPreempted)
	}
	if msg2, err := sess.RecvControl(readCtx); err == nil {
		t.Fatalf("expected session close after session_preempted, got %+v", msg2)
	}
}

func TestDaemonShutdownDoesNotSendSessionPreempted(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "shutdown.sock")
	daemon, err := NewDaemon(DaemonConfig{
		SocketPath: sockPath,
		OnSession: func(sessCtx context.Context, vs *ViewingSession) error {
			if err := vs.Session.SendControl(sessCtx, protocol.ControlMessage{
				Type:           protocol.MessageTypeWorkspaceState,
				WorkspaceState: &protocol.WorkspaceState{FocusedPageID: "p1"},
			}); err != nil {
				return err
			}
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
	waitReady(t, daemon.Ready(), dDone)

	sess, _ := dialAndHandshake(t, ctx, sockPath)
	defer sess.Close()
	assertFocusedPage(t, ctx, sess, "p1")

	dCancel()
	if err := <-dDone; err != nil {
		t.Fatalf("daemon.Run() shutdown error = %v", err)
	}
	assertSessionClosed(t, ctx, sess)
}

func assertResizeEcho(t *testing.T, ctx context.Context, sess transport.Session, want protocol.ResizeEvent) {
	t.Helper()
	req := protocol.ControlMessage{
		Type:   protocol.MessageTypeResize,
		Resize: &want,
	}
	if err := sess.SendControl(ctx, req); err != nil {
		t.Fatalf("SendControl() error = %v", err)
	}
	resp, err := sess.RecvControl(ctx)
	if err != nil || resp.Resize == nil || resp.Resize.Width != want.Width || resp.Resize.Height != want.Height {
		t.Fatalf("echo = %+v, err = %v, want %dx%d", resp, err, want.Width, want.Height)
	}
}

type decodedStream struct {
	sess transport.Session
	dec  media.Decoder
}

type frameSize struct {
	width  int
	height int
}

func TestDaemonDispatchesInputAndReconfiguresViewportAndEncoder(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome + ffmpeg daemon interaction test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	page := newDaemonInteractivePage(t)
	sockPath := filepath.Join(t.TempDir(), "interactive.sock")
	startBrowserDaemon(t, ctx, DaemonConfig{
		SocketPath: sockPath, CDPProxyAddr: "127.0.0.1:0",
		UserDataDir: filepath.Join(t.TempDir(), "profile"),
		InitialURL:  page.url, InitialWidth: 320, InitialHeight: 240, Codec: media.CodecVP8,
	})

	sess, hello := dialAndHandshakeWithViewport(t, ctx, sockPath, protocol.Viewport{Width: 500, Height: 340})
	defer sess.Close()
	assertNonEmptyFocusedPage(t, ctx, sess)
	stream := newDecodedStream(t, sess, hello.Codec)

	page.waitFor(t, 5*time.Second, func(s daemonPageState) bool { return s.width == 500 && s.height == 340 })
	waitForDecodedFrameSize(t, ctx, stream, frameSize{500, 340})

	sendSampleInteraction(t, ctx, sess)
	page.waitFor(t, 5*time.Second, func(s daemonPageState) bool { return s.clicks >= 1 && s.text == "ok" })

	mustSendControl(t, ctx, sess, protocol.ControlMessage{
		Type: protocol.MessageTypeResize, Resize: &protocol.ResizeEvent{Width: 620, Height: 420},
	})
	page.waitFor(t, 5*time.Second, func(s daemonPageState) bool { return s.width == 620 && s.height == 420 })
	waitForDecodedFrameSize(t, ctx, stream, frameSize{620, 420})
}

func newDecodedStream(t *testing.T, sess transport.Session, codec string) decodedStream {
	t.Helper()
	dec, err := media.NewFFmpegDecoder(media.DecoderConfig{Codec: media.Codec(codec)})
	if err != nil {
		t.Fatalf("NewFFmpegDecoder() error = %v", err)
	}
	t.Cleanup(func() { _ = dec.Close() })
	return decodedStream{sess: sess, dec: dec}
}

func mustSendControl(t *testing.T, ctx context.Context, sess transport.Session, msg protocol.ControlMessage) {
	t.Helper()
	if err := sess.SendControl(ctx, msg); err != nil {
		t.Fatalf("SendControl(%s) error = %v", msg.Type, err)
	}
}

func sendSampleInteraction(t *testing.T, ctx context.Context, sess transport.Session) {
	t.Helper()
	for _, msg := range []protocol.ControlMessage{
		{Type: protocol.MessageTypeMouse, Mouse: &protocol.MouseEvent{Action: protocol.MouseDown, Button: protocol.MouseButtonLeft, X: 60, Y: 40}},
		{Type: protocol.MessageTypeMouse, Mouse: &protocol.MouseEvent{Action: protocol.MouseUp, Button: protocol.MouseButtonLeft, X: 60, Y: 40}},
		{Type: protocol.MessageTypeKey, Key: &protocol.KeyEvent{Action: protocol.KeyDown, Key: "o", Code: "KeyO", Text: "o"}},
		{Type: protocol.MessageTypeKey, Key: &protocol.KeyEvent{Action: protocol.KeyDown, Key: "k", Code: "KeyK", Text: "k"}},
	} {
		mustSendControl(t, ctx, sess, msg)
	}
}

func dialAndHandshakeWithViewport(
	t *testing.T,
	ctx context.Context,
	sockPath string,
	vp protocol.Viewport,
) (*transport.StreamSession, protocol.ServerHello) {
	t.Helper()
	conn, err := DialSocket(ctx, sockPath)
	if err != nil {
		t.Fatalf("DialSocket() error = %v", err)
	}
	hello, err := transport.ClientHandshake(ctx, conn, protocol.ClientHello{
		Version:  protocol.Version,
		Viewport: vp,
		Codecs:   []string{"vp8", "h264"},
	})
	if err != nil {
		_ = conn.Close()
		t.Fatalf("ClientHandshake() error = %v", err)
	}
	return transport.NewStreamSession(conn), hello
}

func waitForDecodedFrameSize(t *testing.T, ctx context.Context, stream decodedStream, want frameSize) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		pkt, err := stream.sess.RecvVideo(readCtx)
		cancel()
		if err != nil {
			t.Fatalf("RecvVideo() error = %v", err)
		}
		frame, err := stream.dec.Decode(&media.EncodedPacket{
			Codec:     media.Codec(pkt.Codec),
			Data:      pkt.Data,
			Timestamp: pkt.Timestamp,
			KeyFrame:  pkt.KeyFrame,
		})
		if err != nil {
			continue
		}
		if frame.Width == want.width && frame.Height == want.height {
			return
		}
	}
	t.Fatalf("timed out waiting for decoded video frame %dx%d", want.width, want.height)
}

type daemonPageState struct {
	clicks int
	text   string
	width  int
	height int
}

type daemonInteractivePage struct {
	url string
	mu  sync.Mutex
	cur daemonPageState
}

func newDaemonInteractivePage(t *testing.T) *daemonInteractivePage {
	t.Helper()
	page := &daemonInteractivePage{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/report" {
			q := r.URL.Query()
			page.mu.Lock()
			page.cur.clicks, _ = strconv.Atoi(q.Get("clicks"))
			page.cur.text = q.Get("text")
			page.cur.width, _ = strconv.Atoi(q.Get("w"))
			page.cur.height, _ = strconv.Atoi(q.Get("h"))
			page.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!doctype html>
<html>
<body style="margin:0;background:#1080c0;">
<button id="btn" style="position:fixed;left:0;top:0;width:200px;height:120px;">Click</button>
<input id="box" style="position:fixed;left:0;top:140px;width:200px;height:40px;" />
<script>
let clicks = 0;
const box = document.getElementById('box');
function report() {
  fetch('/report?clicks=' + clicks + '&text=' + encodeURIComponent(box.value) + '&w=' + window.innerWidth + '&h=' + window.innerHeight);
}
document.getElementById('btn').addEventListener('click', () => { clicks++; box.focus(); report(); });
box.addEventListener('input', report);
window.addEventListener('resize', report);
window.addEventListener('load', report);
</script>
</body>
</html>`))
	}))
	t.Cleanup(srv.Close)
	page.url = srv.URL
	return page
}

func (p *daemonInteractivePage) waitFor(t *testing.T, timeout time.Duration, pred func(daemonPageState) bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		snap := p.cur
		p.mu.Unlock()
		if pred(snap) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	p.mu.Lock()
	snap := p.cur
	p.mu.Unlock()
	t.Fatalf("timed out waiting for daemon page state, last = %+v", snap)
}

func TestDaemonHandlesNavigationMultiTabAndPushesWorkspaceState(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome + ffmpeg multi-tab daemon test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	srv := newRGBPagesServer(t)
	sockPath := filepath.Join(t.TempDir(), "multitab.sock")
	startBrowserDaemon(t, ctx, DaemonConfig{
		SocketPath: sockPath, CDPProxyAddr: "127.0.0.1:0",
		UserDataDir: filepath.Join(t.TempDir(), "profile"),
		InitialURL:  srv.URL + "/red", InitialWidth: 320, InitialHeight: 240, Codec: media.CodecVP8,
	})

	sess, hello := dialAndHandshakeWithViewport(t, ctx, sockPath, protocol.Viewport{Width: 320, Height: 240})
	defer sess.Close()
	stream := newDecodedStream(t, sess, hello.Codec)

	initial := waitForSessionWorkspaceState(t, ctx, sess, func(s protocol.WorkspaceState) bool {
		return len(s.Pages) == 1 && s.FocusedPageID != ""
	})
	exerciseDaemonNavHistory(t, ctx, stream, srv.URL)
	exerciseDaemonTabControls(t, ctx, stream, daemonTabEnv{baseURL: srv.URL, tab1: initial.FocusedPageID})
}

type daemonTabEnv struct {
	baseURL string
	tab1    string
}

func newRGBPagesServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/green":
			_, _ = w.Write([]byte(`<!doctype html><html><head><title>Green Page</title></head><body style="margin:0;background:#20c840;"></body></html>`))
		case "/blue":
			_, _ = w.Write([]byte(`<!doctype html><html><head><title>Blue Page</title></head><body style="margin:0;background:#2040e0;"></body></html>`))
		default:
			_, _ = w.Write([]byte(`<!doctype html><html><head><title>Red Page</title></head><body style="margin:0;background:#e02020;"></body></html>`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func exerciseDaemonNavHistory(t *testing.T, ctx context.Context, stream decodedStream, baseURL string) {
	t.Helper()
	mustSendControl(t, ctx, stream.sess, protocol.ControlMessage{
		Type: protocol.MessageTypeNavigate, Navigate: &protocol.NavigateEvent{Action: protocol.NavigateURL, URL: baseURL + "/green"},
	})
	waitForSessionWorkspaceState(t, ctx, stream.sess, func(s protocol.WorkspaceState) bool {
		return hasFocusedTitleURL(s, "Green Page", "/green")
	})
	waitForDecodedColor(t, ctx, stream, func(r, g, b byte) bool { return r < 80 && g > 150 && b < 100 })

	mustSendControl(t, ctx, stream.sess, protocol.ControlMessage{
		Type: protocol.MessageTypeNavigate, Navigate: &protocol.NavigateEvent{Action: protocol.NavigateBack},
	})
	waitForSessionWorkspaceState(t, ctx, stream.sess, func(s protocol.WorkspaceState) bool {
		return hasFocusedTitleURL(s, "Red Page", "/red")
	})

	mustSendControl(t, ctx, stream.sess, protocol.ControlMessage{
		Type: protocol.MessageTypeNavigate, Navigate: &protocol.NavigateEvent{Action: protocol.NavigateForward},
	})
	waitForSessionWorkspaceState(t, ctx, stream.sess, func(s protocol.WorkspaceState) bool {
		return hasFocusedTitleURL(s, "Green Page", "/green")
	})
}

func exerciseDaemonTabControls(t *testing.T, ctx context.Context, stream decodedStream, env daemonTabEnv) {
	t.Helper()
	mustSendControl(t, ctx, stream.sess, protocol.ControlMessage{
		Type: protocol.MessageTypeTab, Tab: &protocol.TabEvent{Action: protocol.TabNew, URL: env.baseURL + "/blue"},
	})
	stateTwo := waitForSessionWorkspaceState(t, ctx, stream.sess, func(s protocol.WorkspaceState) bool {
		return len(s.Pages) == 2 && hasFocusedTitleURL(s, "Blue Page", "/blue")
	})
	tab2 := stateTwo.FocusedPageID
	waitForDecodedColor(t, ctx, stream, func(r, g, b byte) bool { return r < 80 && g < 110 && b > 170 })

	mustSendControl(t, ctx, stream.sess, protocol.ControlMessage{
		Type: protocol.MessageTypeTab, Tab: &protocol.TabEvent{Action: protocol.TabSelect, PageID: env.tab1},
	})
	waitForSessionWorkspaceState(t, ctx, stream.sess, func(s protocol.WorkspaceState) bool { return s.FocusedPageID == env.tab1 })
	waitForDecodedColor(t, ctx, stream, func(r, g, b byte) bool { return r < 80 && g > 150 && b < 100 })

	mustSendControl(t, ctx, stream.sess, protocol.ControlMessage{
		Type: protocol.MessageTypeTab, Tab: &protocol.TabEvent{Action: protocol.TabClose, PageID: tab2},
	})
	waitForSessionWorkspaceState(t, ctx, stream.sess, func(s protocol.WorkspaceState) bool {
		return len(s.Pages) == 1 && s.FocusedPageID == env.tab1
	})
}

func waitForSessionWorkspaceState(
	t *testing.T,
	ctx context.Context,
	sess transport.Session,
	pred func(protocol.WorkspaceState) bool,
) protocol.WorkspaceState {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	var last protocol.WorkspaceState
	for time.Now().Before(deadline) {
		readCtx, cancel := context.WithTimeout(ctx, time.Until(deadline))
		msg, err := sess.RecvControl(readCtx)
		cancel()
		if err != nil {
			t.Fatalf("RecvControl() error = %v (last state = %+v)", err, last)
		}
		if msg.Type == protocol.MessageTypeWorkspaceState && msg.WorkspaceState != nil {
			last = *msg.WorkspaceState
			if pred(last) {
				return last
			}
		}
	}
	t.Fatalf("timed out waiting for WorkspaceState, last = %+v", last)
	return last
}

func hasFocusedTitleURL(s protocol.WorkspaceState, titleSubstr, urlSubstr string) bool {
	for _, p := range s.Pages {
		if p.PageID == s.FocusedPageID {
			return strings.Contains(p.Title, titleSubstr) && strings.Contains(p.URL, urlSubstr)
		}
	}
	return false
}

func waitForDecodedColor(t *testing.T, ctx context.Context, stream decodedStream, match func(r, g, b byte) bool) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		pkt, err := stream.sess.RecvVideo(readCtx)
		cancel()
		if err != nil {
			t.Fatalf("RecvVideo() error = %v", err)
		}
		frame, err := stream.dec.Decode(&media.EncodedPacket{
			Codec:     media.Codec(pkt.Codec),
			Data:      pkt.Data,
			Timestamp: pkt.Timestamp,
			KeyFrame:  pkt.KeyFrame,
		})
		if err != nil {
			continue
		}
		idx := ((frame.Height/2)*frame.Width + (frame.Width / 2)) * 4
		if match(frame.Data[idx], frame.Data[idx+1], frame.Data[idx+2]) {
			return
		}
	}
	t.Fatal("timed out waiting for decoded video frame matching color")
}

func TestDaemonAgentSpaceSyncViewportPreservationAndTakeover(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome + ffmpeg Agent Space daemon test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()

	userPage := newDaemonInteractivePage(t)
	agentPage := newDaemonInteractivePage(t)
	sockPath := filepath.Join(t.TempDir(), "agent-space.sock")
	daemon := startRealBrowserDaemonWithProfile(t, ctx, DaemonConfig{
		SocketPath: sockPath, CDPProxyAddr: "127.0.0.1:0",
		UserDataDir: filepath.Join(t.TempDir(), "profile"),
		InitialURL:  userPage.url, InitialWidth: 480, InitialHeight: 280, Codec: media.CodecVP8,
	})

	sess, hello := dialAndHandshakeWithViewport(t, ctx, sockPath, protocol.Viewport{Width: 480, Height: 280})
	defer sess.Close()
	stream := newDecodedStream(t, sess, hello.Codec)

	initial := waitForSessionWorkspaceState(t, ctx, sess, func(s protocol.WorkspaceState) bool {
		return len(s.Pages) == 1 && s.FocusedPageID != ""
	})
	agentCDP := dialDaemonProxyCDP(t, ctx, daemon.CDPProxyAddr())
	agentPageID, agentSessID := openAgentPage1000x500(t, ctx, agentCDP, agentPage)

	env := agentTakeoverEnv{
		stream: stream, agentCDP: agentCDP, agentPage: agentPage, userPage: userPage,
		userPageID: initial.FocusedPageID, agentPageID: agentPageID, agentSessID: agentSessID,
	}
	verifyAgentSpaceSelectAndViewportPreserve(t, ctx, env)
	verifyAgentSpaceTakeoverPauseAndReturn(t, ctx, env)
}

type agentTakeoverEnv struct {
	stream      decodedStream
	agentCDP    *daemonTestCDP
	agentPage   *daemonInteractivePage
	userPage    *daemonInteractivePage
	userPageID  string
	agentPageID string
	agentSessID string
}

func openAgentPage1000x500(t *testing.T, ctx context.Context, agentCDP *daemonTestCDP, agentPage *daemonInteractivePage) (string, string) {
	t.Helper()
	agentPageID, agentSessID := agentCDP.createAndAttach(t, ctx, "about:blank")
	agentCDP.mustCall(t, ctx, daemonCDPCall{
		sessionID: agentSessID, method: "Emulation.setDeviceMetricsOverride",
		params: map[string]any{"width": 1000, "height": 500, "deviceScaleFactor": 1, "mobile": false},
	})
	agentCDP.mustCall(t, ctx, daemonCDPCall{
		sessionID: agentSessID, method: "Page.navigate", params: map[string]any{"url": agentPage.url},
	})
	agentPage.waitFor(t, 5*time.Second, func(s daemonPageState) bool { return s.width == 1000 && s.height == 500 })
	return agentPageID, agentSessID
}

func verifyAgentSpaceSelectAndViewportPreserve(t *testing.T, ctx context.Context, env agentTakeoverEnv) {
	t.Helper()
	waitForSessionWorkspaceState(t, ctx, env.stream.sess, func(s protocol.WorkspaceState) bool {
		for _, p := range s.Pages {
			if p.PageID == env.agentPageID && p.Kind == protocol.WorkspaceAgent && p.Space == "agent" {
				return true
			}
		}
		return false
	})
	mustSendControl(t, ctx, env.stream.sess, protocol.ControlMessage{
		Type: protocol.MessageTypeTab, Tab: &protocol.TabEvent{Action: protocol.TabSelect, PageID: env.agentPageID},
	})
	waitForSessionWorkspaceState(t, ctx, env.stream.sess, func(s protocol.WorkspaceState) bool {
		for _, p := range s.Pages {
			if p.PageID == env.agentPageID && s.FocusedPageID == env.agentPageID && p.Width == 1000 && p.Height == 500 {
				return true
			}
		}
		return false
	})
	waitForDecodedFrameSize(t, ctx, env.stream, frameSize{1000, 500})

	mustSendControl(t, ctx, env.stream.sess, protocol.ControlMessage{
		Type: protocol.MessageTypeResize, Resize: &protocol.ResizeEvent{Width: 400, Height: 300},
	})
	time.Sleep(200 * time.Millisecond)
	env.agentPage.mu.Lock()
	gotW, gotH := env.agentPage.cur.width, env.agentPage.cur.height
	env.agentPage.mu.Unlock()
	if gotW != 1000 || gotH != 500 {
		t.Fatalf("Agent Space viewport mutated after Viewer resize: got %dx%d, want 1000x500", gotW, gotH)
	}
}

func verifyAgentSpaceTakeoverPauseAndReturn(t *testing.T, ctx context.Context, env agentTakeoverEnv) {
	t.Helper()
	evalCall := daemonCDPCall{sessionID: env.agentSessID, method: "Runtime.evaluate", params: map[string]any{"expression": "1+1"}}

	mustSendControl(t, ctx, env.stream.sess, protocol.ControlMessage{
		Type: protocol.MessageTypeTakeover, Takeover: &protocol.TakeoverEvent{Space: "agent", Paused: true},
	})
	waitForSessionWorkspaceState(t, ctx, env.stream.sess, func(s protocol.WorkspaceState) bool {
		return pagePausedInState(s, env.agentPageID, true)
	})
	if pausedErr := env.agentCDP.callRaw(t, ctx, evalCall); !strings.Contains(strings.ToLower(pausedErr), "takeover") {
		t.Fatalf("Agent write while paused error = %q, want clear takeover error", pausedErr)
	}

	mustSendControl(t, ctx, env.stream.sess, protocol.ControlMessage{
		Type: protocol.MessageTypeTakeover, Takeover: &protocol.TakeoverEvent{Space: "agent", Paused: false},
	})
	waitForSessionWorkspaceState(t, ctx, env.stream.sess, func(s protocol.WorkspaceState) bool {
		return pagePausedInState(s, env.agentPageID, false)
	})
	if errMsg := env.agentCDP.callRaw(t, ctx, evalCall); errMsg != "" {
		t.Fatalf("Agent write after resume failed: %s", errMsg)
	}

	mustSendControl(t, ctx, env.stream.sess, protocol.ControlMessage{
		Type: protocol.MessageTypeTab, Tab: &protocol.TabEvent{Action: protocol.TabSelect, PageID: env.userPageID},
	})
	env.userPage.waitFor(t, 5*time.Second, func(s daemonPageState) bool { return s.width == 400 && s.height == 300 })
}

func pagePausedInState(s protocol.WorkspaceState, pageID string, wantPaused bool) bool {
	for _, p := range s.Pages {
		if p.PageID == pageID && p.AgentPaused == wantPaused {
			return true
		}
	}
	return false
}

func TestDaemonPreservesMultiTabUserSpaceAcrossViewerPreemption(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome reconnect multi-tab test in short mode")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()

	srv := newTwoPageHTTPServer(t)
	sockPath := filepath.Join(t.TempDir(), "reconnect-tabs.sock")
	daemon := startRealBrowserDaemon(t, ctx, sockPath, srv.URL+"/one")

	sess1, _ := dialAndHandshakeWithViewport(t, ctx, sockPath, protocol.Viewport{Width: 400, Height: 240})
	defer sess1.Close()

	initState := waitForSessionWorkspaceState(t, ctx, sess1, func(s protocol.WorkspaceState) bool {
		return len(s.Pages) == 1 && s.FocusedPageID != ""
	})
	tab1 := initState.FocusedPageID

	if err := sess1.SendControl(ctx, protocol.ControlMessage{
		Type: protocol.MessageTypeTab,
		Tab:  &protocol.TabEvent{Action: protocol.TabNew, URL: srv.URL + "/two"},
	}); err != nil {
		t.Fatalf("SendControl(TabNew) error = %v", err)
	}
	stateTwo := waitForSessionWorkspaceState(t, ctx, sess1, func(s protocol.WorkspaceState) bool {
		return len(s.Pages) == 2 && s.FocusedPageID != "" && s.FocusedPageID != tab1
	})
	tab2 := stateTwo.FocusedPageID

	if err := sess1.SendControl(ctx, protocol.ControlMessage{
		Type: protocol.MessageTypeTab,
		Tab:  &protocol.TabEvent{Action: protocol.TabSelect, PageID: tab1},
	}); err != nil {
		t.Fatalf("SendControl(TabSelect) error = %v", err)
	}
	waitForSessionWorkspaceState(t, ctx, sess1, func(s protocol.WorkspaceState) bool {
		return len(s.Pages) == 2 && s.FocusedPageID == tab1
	})

	sess2, _ := dialAndHandshakeWithViewport(t, ctx, sockPath, protocol.Viewport{Width: 400, Height: 240})
	defer sess2.Close()

	resumed := waitForSessionWorkspaceState(t, ctx, sess2, func(s protocol.WorkspaceState) bool {
		return len(s.Pages) == 2 && s.FocusedPageID == tab1
	})
	assertHasUserPages(t, resumed, tab1, tab2)
	assertProxyHidesPages(t, daemon.CDPProxyAddr(), tab1, tab2)
}

func assertProxyHidesPages(t *testing.T, addr string, pageIDs ...string) {
	t.Helper()
	resp, err := http.Get("http://" + addr + "/json/list")
	if err != nil {
		t.Fatalf("GET /json/list error = %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	for _, id := range pageIDs {
		if strings.Contains(string(body), id) {
			t.Fatalf("Agent Space /json/list leaked User Space page %q: %s", id, string(body))
		}
	}
}

func newTwoPageHTTPServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprintf(w, `<!doctype html><html><head><title>%s</title></head><body>%s</body></html>`, r.URL.Path, r.URL.Path)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func startRealBrowserDaemon(t *testing.T, ctx context.Context, sockPath, initialURL string) *Daemon {
	t.Helper()
	daemon, err := NewDaemon(DaemonConfig{
		SocketPath:    sockPath,
		CDPProxyAddr:  "127.0.0.1:0",
		UserDataDir:   filepath.Join(t.TempDir(), "profile"),
		InitialURL:    initialURL,
		InitialWidth:  400,
		InitialHeight: 240,
		Codec:         media.CodecVP8,
	})
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}
	dCtx, dCancel := context.WithCancel(ctx)
	dDone := make(chan error, 1)
	go func() { dDone <- daemon.Run(dCtx) }()
	t.Cleanup(func() { dCancel(); <-dDone })
	waitReady(t, daemon.Ready(), dDone)
	return daemon
}

func assertHasUserPages(t *testing.T, state protocol.WorkspaceState, wantIDs ...string) {
	t.Helper()
	seen := make(map[string]protocol.WorkspaceKind, len(state.Pages))
	for _, p := range state.Pages {
		seen[p.PageID] = p.Kind
	}
	for _, id := range wantIDs {
		if seen[id] != protocol.WorkspaceUser {
			t.Fatalf("page %q missing or not user in state: %+v", id, state)
		}
	}
}

type daemonTestCDP struct {
	conn   *websocket.Conn
	nextID int64
}

func dialDaemonProxyCDP(t *testing.T, ctx context.Context, addr string) *daemonTestCDP {
	t.Helper()
	resp, err := http.Get("http://" + addr + "/json/version")
	if err != nil {
		t.Fatalf("GET /json/version error = %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var ver struct {
		WS string `json:"webSocketDebuggerUrl"`
	}
	if err := json.Unmarshal(body, &ver); err != nil || ver.WS == "" {
		t.Fatalf("decode /json/version %q: %v", string(body), err)
	}
	conn, _, err := websocket.Dial(ctx, ver.WS, nil)
	if err != nil {
		t.Fatalf("dial %s error = %v", ver.WS, err)
	}
	conn.SetReadLimit(16 << 20)
	t.Cleanup(func() { _ = conn.CloseNow() })
	return &daemonTestCDP{conn: conn}
}

type daemonCDPCall struct {
	sessionID string
	method    string
	params    any
}

func (c *daemonTestCDP) callRaw(t *testing.T, ctx context.Context, call daemonCDPCall) string {
	t.Helper()
	_, errMsg := c.callFull(t, ctx, call)
	return errMsg
}

func (c *daemonTestCDP) mustCall(t *testing.T, ctx context.Context, call daemonCDPCall) []byte {
	t.Helper()
	res, errMsg := c.callFull(t, ctx, call)
	if errMsg != "" {
		t.Fatalf("CDP %s error: %s", call.method, errMsg)
	}
	return res
}

func (c *daemonTestCDP) callFull(t *testing.T, ctx context.Context, call daemonCDPCall) ([]byte, string) {
	t.Helper()
	c.nextID++
	id := c.nextID
	req := map[string]any{"id": id, "method": call.method}
	if call.sessionID != "" {
		req["sessionId"] = call.sessionID
	}
	if call.params != nil {
		req["params"] = call.params
	}
	raw, _ := json.Marshal(req)
	if err := c.conn.Write(ctx, websocket.MessageText, raw); err != nil {
		t.Fatalf("CDP write %s: %v", call.method, err)
	}
	for {
		_, data, err := c.conn.Read(ctx)
		if err != nil {
			t.Fatalf("CDP read %s: %v", call.method, err)
		}
		var env map[string]any
		if json.Unmarshal(data, &env) != nil {
			continue
		}
		idF, ok := env["id"].(float64)
		if !ok || int64(idF) != id {
			continue
		}
		if errObj, ok := env["error"].(map[string]any); ok {
			msgStr, _ := errObj["message"].(string)
			return nil, msgStr
		}
		resBytes, _ := json.Marshal(env["result"])
		return resBytes, ""
	}
}

func (c *daemonTestCDP) createAndAttach(t *testing.T, ctx context.Context, url string) (string, string) {
	t.Helper()
	createdBytes := c.mustCall(t, ctx, daemonCDPCall{method: "Target.createTarget", params: map[string]any{"url": url}})
	var created struct {
		TargetID string `json:"targetId"`
	}
	_ = json.Unmarshal(createdBytes, &created)
	attachedBytes := c.mustCall(t, ctx, daemonCDPCall{
		method: "Target.attachToTarget",
		params: map[string]any{"targetId": created.TargetID, "flatten": true},
	})
	var attached struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(attachedBytes, &attached)
	return created.TargetID, attached.SessionID
}

func TestDaemonNegotiateIdleLosslessCompatibility(t *testing.T) {
	daemon, err := NewDaemon(DaemonConfig{
		SocketPath: filepath.Join(t.TempDir(), "neg.sock"),
		Codec:      media.CodecH264,
		OnSession:  func(context.Context, *ViewingSession) error { return nil },
	})
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}

	cases := []struct {
		name      string
		client    protocol.ClientHello
		wantCodec string
		wantIdle  bool
	}{
		{
			name:      "v1 peer without IdleLossless stays single-codec",
			client:    protocol.ClientHello{Version: protocol.Version, Codecs: []string{"h264", "vp8"}},
			wantCodec: "h264",
			wantIdle:  false,
		},
		{
			name:      "remote lossy peer advertising IdleLossless enables refinement",
			client:    protocol.ClientHello{Version: protocol.Version, Codecs: []string{"h264", "vp8"}, IdleLossless: true},
			wantCodec: "h264",
			wantIdle:  true,
		},
		{
			name:      "vp8 lossy peer advertising IdleLossless enables refinement",
			client:    protocol.ClientHello{Version: protocol.Version, Codecs: []string{"vp8"}, IdleLossless: true},
			wantCodec: "vp8",
			wantIdle:  true,
		},
		{
			name:      "local raw session never enables IdleLossless",
			client:    protocol.ClientHello{Version: protocol.Version, Codecs: []string{"raw", "h264"}, IdleLossless: true},
			wantCodec: "raw",
			wantIdle:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := daemon.negotiateHello(tc.client, &activeSession{})
			if got.Error != "" {
				t.Fatalf("negotiateHello() error = %q", got.Error)
			}
			if got.Codec != tc.wantCodec || got.IdleLossless != tc.wantIdle {
				t.Fatalf("negotiateHello() = {Codec:%q IdleLossless:%v}, want {Codec:%q IdleLossless:%v}",
					got.Codec, got.IdleLossless, tc.wantCodec, tc.wantIdle)
			}
		})
	}
}

func TestDaemonNegotiateTileDiffCompatibility(t *testing.T) {
	daemon, err := NewDaemon(DaemonConfig{
		SocketPath: filepath.Join(t.TempDir(), "neg-tile.sock"),
		Codec:      media.CodecH264,
		OnSession:  func(context.Context, *ViewingSession) error { return nil },
	})
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}

	cases := []struct {
		name         string
		client       protocol.ClientHello
		wantCodec    string
		wantIdle     bool
		wantTileDiff bool
	}{
		{
			name:         "older peer without TileDiff stays off",
			client:       protocol.ClientHello{Version: protocol.Version, Codecs: []string{"h264"}, IdleLossless: true},
			wantCodec:    "h264",
			wantIdle:     true,
			wantTileDiff: false,
		},
		{
			name:         "TileDiff without IdleLossless stays off",
			client:       protocol.ClientHello{Version: protocol.Version, Codecs: []string{"h264"}, TileDiff: true},
			wantCodec:    "h264",
			wantIdle:     false,
			wantTileDiff: false,
		},
		{
			name:         "remote h264 with IdleLossless and TileDiff enables both",
			client:       protocol.ClientHello{Version: protocol.Version, Codecs: []string{"h264", "vp8"}, IdleLossless: true, TileDiff: true},
			wantCodec:    "h264",
			wantIdle:     true,
			wantTileDiff: true,
		},
		{
			name:         "local raw session never enables TileDiff",
			client:       protocol.ClientHello{Version: protocol.Version, Codecs: []string{"raw", "h264"}, IdleLossless: true, TileDiff: true},
			wantCodec:    "raw",
			wantIdle:     false,
			wantTileDiff: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := daemon.negotiateHello(tc.client, &activeSession{})
			if got.Error != "" {
				t.Fatalf("negotiateHello() error = %q", got.Error)
			}
			if got.Codec != tc.wantCodec || got.IdleLossless != tc.wantIdle || got.TileDiff != tc.wantTileDiff {
				t.Fatalf("negotiateHello() = {Codec:%q IdleLossless:%v TileDiff:%v}, want {Codec:%q IdleLossless:%v TileDiff:%v}",
					got.Codec, got.IdleLossless, got.TileDiff, tc.wantCodec, tc.wantIdle, tc.wantTileDiff)
			}
		})
	}
}
