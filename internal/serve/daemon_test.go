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
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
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
	sockPath := filepath.Join(t.TempDir(), "proxy.sock")

	daemon, err := NewDaemon(DaemonConfig{
		SocketPath:    sockPath,
		CDPProxyAddr:  "127.0.0.1:0",
		UserDataDir:   userDataDir,
		InitialURL:    pageSrv.URL,
		InitialWidth:  320,
		InitialHeight: 240,
	})
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}

	runCtx, runCancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- daemon.Run(runCtx) }()
	t.Cleanup(func() {
		runCancel()
		<-done
	})
	waitReady(t, daemon.Ready(), done)

	proxyBase := "http://" + daemon.CDPProxyAddr()
	version1 := fetchProxyJSONMap(t, proxyBase+"/json/version")
	ws1, _ := version1["webSocketDebuggerUrl"].(string)
	if !strings.HasPrefix(ws1, "ws://"+daemon.CDPProxyAddr()+"/devtools/browser/") {
		t.Fatalf("initial /json/version ws = %q, want proxy prefix", ws1)
	}

	// User Space page must be hidden from default Agent Space even before any Viewer attaches.
	list := fetchProxyJSONList(t, proxyBase+"/json/list")
	if countPageTargets(list) != 0 {
		t.Fatalf("initial /json/list exposed User Space pages: %v", list)
	}

	// Crash the managed Chrome process and verify Host Daemon updates CDP proxy upstream automatically.
	chromePID := findProcessByArg(t, userDataDir)
	if err := syscall.Kill(chromePID, syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL chrome pid %d: %v", chromePID, err)
	}

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		version2, ok := tryFetchProxyJSONMap(proxyBase + "/json/version")
		if ok {
			ws2, _ := version2["webSocketDebuggerUrl"].(string)
			if ws2 != "" && ws2 != ws1 {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("CDP proxy did not switch to restarted Chrome upstream (still %q)", ws1)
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

func findProcessByArg(t *testing.T, needle string) int {
	t.Helper()
	out, err := exec.Command("ps", "-eo", "pid=,args=").Output()
	if err != nil {
		t.Fatalf("ps error = %v", err)
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		if !strings.Contains(line, needle) || strings.Contains(line, "--type=") {
			continue
		}
		trimmed := strings.TrimSpace(line)
		pidStr, _, ok := strings.Cut(trimmed, " ")
		if !ok {
			continue
		}
		if pid, err := strconv.Atoi(pidStr); err == nil && pid > 0 {
			return pid
		}
	}
	t.Fatalf("could not find chrome browser process containing %q", needle)
	return 0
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

func TestDaemonDispatchesInputAndReconfiguresViewportAndEncoder(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome + ffmpeg daemon interaction test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	page := newDaemonInteractivePage(t)
	sockPath := filepath.Join(t.TempDir(), "interactive.sock")
	startBrowserDaemon(t, ctx, DaemonConfig{
		SocketPath:    sockPath,
		CDPProxyAddr:  "127.0.0.1:0",
		UserDataDir:   filepath.Join(t.TempDir(), "profile"),
		InitialURL:    page.url,
		InitialWidth:  320,
		InitialHeight: 240,
		Codec:         media.CodecVP8,
	})

	sess, hello := dialAndHandshakeWithViewport(t, ctx, sockPath, protocol.Viewport{Width: 500, Height: 340})
	defer sess.Close()
	assertNonEmptyFocusedPage(t, ctx, sess)

	dec, err := media.NewFFmpegDecoder(media.DecoderConfig{Codec: media.Codec(hello.Codec)})
	if err != nil {
		t.Fatalf("NewFFmpegDecoder() error = %v", err)
	}
	defer dec.Close()

	page.waitFor(t, 5*time.Second, func(s daemonPageState) bool {
		return s.width == 500 && s.height == 340
	})
	waitForDecodedFrameSize(t, ctx, sess, dec, 500, 340)

	for _, msg := range []protocol.ControlMessage{
		{Type: protocol.MessageTypeMouse, Mouse: &protocol.MouseEvent{Action: protocol.MouseDown, Button: protocol.MouseButtonLeft, X: 60, Y: 40}},
		{Type: protocol.MessageTypeMouse, Mouse: &protocol.MouseEvent{Action: protocol.MouseUp, Button: protocol.MouseButtonLeft, X: 60, Y: 40}},
		{Type: protocol.MessageTypeKey, Key: &protocol.KeyEvent{Action: protocol.KeyDown, Key: "o", Code: "KeyO", Text: "o"}},
		{Type: protocol.MessageTypeKey, Key: &protocol.KeyEvent{Action: protocol.KeyDown, Key: "k", Code: "KeyK", Text: "k"}},
	} {
		if err := sess.SendControl(ctx, msg); err != nil {
			t.Fatalf("SendControl(%s) error = %v", msg.Type, err)
		}
	}
	page.waitFor(t, 5*time.Second, func(s daemonPageState) bool {
		return s.clicks >= 1 && s.text == "ok"
	})

	if err := sess.SendControl(ctx, protocol.ControlMessage{
		Type:   protocol.MessageTypeResize,
		Resize: &protocol.ResizeEvent{Width: 620, Height: 420},
	}); err != nil {
		t.Fatalf("SendControl(resize) error = %v", err)
	}
	page.waitFor(t, 5*time.Second, func(s daemonPageState) bool {
		return s.width == 620 && s.height == 420
	})
	waitForDecodedFrameSize(t, ctx, sess, dec, 620, 420)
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
	return transport.NewStreamSession(conn, conn, conn), hello
}

func waitForDecodedFrameSize(
	t *testing.T,
	ctx context.Context,
	sess transport.Session,
	dec media.Decoder,
	wantW, wantH int,
) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		pkt, err := sess.RecvVideo(readCtx)
		cancel()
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
			continue
		}
		if frame.Width == wantW && frame.Height == wantH {
			return
		}
	}
	t.Fatalf("timed out waiting for decoded video frame %dx%d", wantW, wantH)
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
	defer srv.Close()

	sockPath := filepath.Join(t.TempDir(), "multitab.sock")
	startBrowserDaemon(t, ctx, DaemonConfig{
		SocketPath:    sockPath,
		CDPProxyAddr:  "127.0.0.1:0",
		UserDataDir:   filepath.Join(t.TempDir(), "profile"),
		InitialURL:    srv.URL + "/red",
		InitialWidth:  320,
		InitialHeight: 240,
		Codec:         media.CodecVP8,
	})

	sess, hello := dialAndHandshakeWithViewport(t, ctx, sockPath, protocol.Viewport{Width: 320, Height: 240})
	defer sess.Close()

	dec, err := media.NewFFmpegDecoder(media.DecoderConfig{Codec: media.Codec(hello.Codec)})
	if err != nil {
		t.Fatalf("NewFFmpegDecoder() error = %v", err)
	}
	defer dec.Close()

	initial := waitForSessionWorkspaceState(t, ctx, sess, func(s protocol.WorkspaceState) bool {
		return len(s.Pages) == 1 && s.FocusedPageID != ""
	})
	tab1 := initial.FocusedPageID

	if err := sess.SendControl(ctx, protocol.ControlMessage{
		Type:     protocol.MessageTypeNavigate,
		Navigate: &protocol.NavigateEvent{Action: protocol.NavigateURL, URL: srv.URL + "/green"},
	}); err != nil {
		t.Fatalf("SendControl(navigate /green) error = %v", err)
	}
	waitForSessionWorkspaceState(t, ctx, sess, func(s protocol.WorkspaceState) bool {
		return hasFocusedTitleURL(s, "Green Page", "/green")
	})
	waitForDecodedColor(t, ctx, sess, dec, func(r, g, b byte) bool {
		return r < 80 && g > 150 && b < 100
	})

	if err := sess.SendControl(ctx, protocol.ControlMessage{
		Type:     protocol.MessageTypeNavigate,
		Navigate: &protocol.NavigateEvent{Action: protocol.NavigateBack},
	}); err != nil {
		t.Fatalf("SendControl(back) error = %v", err)
	}
	waitForSessionWorkspaceState(t, ctx, sess, func(s protocol.WorkspaceState) bool {
		return hasFocusedTitleURL(s, "Red Page", "/red")
	})

	if err := sess.SendControl(ctx, protocol.ControlMessage{
		Type:     protocol.MessageTypeNavigate,
		Navigate: &protocol.NavigateEvent{Action: protocol.NavigateForward},
	}); err != nil {
		t.Fatalf("SendControl(forward) error = %v", err)
	}
	waitForSessionWorkspaceState(t, ctx, sess, func(s protocol.WorkspaceState) bool {
		return hasFocusedTitleURL(s, "Green Page", "/green")
	})

	if err := sess.SendControl(ctx, protocol.ControlMessage{
		Type: protocol.MessageTypeTab,
		Tab:  &protocol.TabEvent{Action: protocol.TabNew, URL: srv.URL + "/blue"},
	}); err != nil {
		t.Fatalf("SendControl(tab new) error = %v", err)
	}
	stateWithTwo := waitForSessionWorkspaceState(t, ctx, sess, func(s protocol.WorkspaceState) bool {
		return len(s.Pages) == 2 && hasFocusedTitleURL(s, "Blue Page", "/blue")
	})
	tab2 := stateWithTwo.FocusedPageID
	waitForDecodedColor(t, ctx, sess, dec, func(r, g, b byte) bool {
		return r < 80 && g < 110 && b > 170
	})

	if err := sess.SendControl(ctx, protocol.ControlMessage{
		Type: protocol.MessageTypeTab,
		Tab:  &protocol.TabEvent{Action: protocol.TabSelect, PageID: tab1},
	}); err != nil {
		t.Fatalf("SendControl(tab select) error = %v", err)
	}
	waitForSessionWorkspaceState(t, ctx, sess, func(s protocol.WorkspaceState) bool {
		return s.FocusedPageID == tab1
	})
	waitForDecodedColor(t, ctx, sess, dec, func(r, g, b byte) bool {
		return r < 80 && g > 150 && b < 100
	})

	if err := sess.SendControl(ctx, protocol.ControlMessage{
		Type: protocol.MessageTypeTab,
		Tab:  &protocol.TabEvent{Action: protocol.TabClose, PageID: tab2},
	}); err != nil {
		t.Fatalf("SendControl(tab close) error = %v", err)
	}
	waitForSessionWorkspaceState(t, ctx, sess, func(s protocol.WorkspaceState) bool {
		return len(s.Pages) == 1 && s.FocusedPageID == tab1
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

func waitForDecodedColor(
	t *testing.T,
	ctx context.Context,
	sess transport.Session,
	dec media.Decoder,
	match func(r, g, b byte) bool,
) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		pkt, err := sess.RecvVideo(readCtx)
		cancel()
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
			continue
		}
		idx := ((frame.Height/2)*frame.Width + (frame.Width / 2)) * 4
		if match(frame.Data[idx], frame.Data[idx+1], frame.Data[idx+2]) {
			return
		}
	}
	t.Fatal("timed out waiting for decoded video frame matching color")
}
