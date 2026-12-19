//go:build unix

package e2e

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/transport"
)

var testBinaryPath string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "tb-e2e-bin-*")
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "e2e: create bin dir: %v\n", err)
		os.Exit(1)
	}

	binPath, err := BuildBinary(dir)
	if err != nil {
		_ = os.RemoveAll(dir)
		_, _ = fmt.Fprintf(os.Stderr, "e2e: %v\n", err)
		os.Exit(1)
	}
	testBinaryPath = binPath

	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func TestConnectNoAutostartFailsFast(t *testing.T) {
	h := NewHarness(t, testBinaryPath)

	res, err := h.RunCommand(t.Context(), "connect", "--no-autostart", "--socket", h.SocketPath)
	if err == nil {
		t.Fatalf("expected non-zero exit when daemon is absent, stdout=%q stderr=%q", res.Stdout, res.Stderr)
	}
	if !strings.Contains(res.Stderr, "autostart disabled") {
		t.Fatalf("stderr = %q, want mention of autostart disabled", res.Stderr)
	}
	if h.DaemonPID() != 0 {
		t.Fatalf("expected no daemon started, found pid %d", h.DaemonPID())
	}
}

func TestAttachAutostartsDetachedDaemonAndSurvivesDisconnect(t *testing.T) {
	h := NewHarness(t, testBinaryPath)

	viewer, err := h.StartAttach(t.Context(), pty.Winsize{Rows: 30, Cols: 100, X: 1000, Y: 600})
	if err != nil {
		t.Fatalf("StartAttach() error = %v", err)
	}
	defer viewer.Close()

	daemonPID := waitForDaemonPID(t, h)
	if err := h.WaitForSocket(t.Context(), 3*time.Second); err != nil {
		t.Fatalf("WaitForSocket() error = %v", err)
	}

	if err := viewer.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("Signal(SIGTERM) error = %v", err)
	}
	waitCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := viewer.Wait(waitCtx); err != nil {
		t.Fatalf("viewer exit error = %v, output=%q", err, viewer.Output())
	}

	if gotPID := h.DaemonPID(); gotPID != daemonPID {
		t.Fatalf("daemon pid after viewer disconnect = %d, want %d", gotPID, daemonPID)
	}
	verifyDaemonAcceptsSession(t, h.SocketPath)
}

func TestAttachPreemptsExistingViewingSession(t *testing.T) {
	h := NewHarness(t, testBinaryPath)

	first, err := h.StartAttach(t.Context(), pty.Winsize{})
	if err != nil {
		t.Fatalf("StartAttach(first) error = %v", err)
	}
	defer first.Close()

	daemonPID := waitForDaemonPID(t, h)
	if err := h.WaitForSocket(t.Context(), 3*time.Second); err != nil {
		t.Fatalf("WaitForSocket() error = %v", err)
	}
	waitForViewerFrame(t, first)

	second, err := h.StartAttach(t.Context(), pty.Winsize{})
	if err != nil {
		t.Fatalf("StartAttach(second) error = %v", err)
	}
	defer second.Close()

	preemptCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := first.Wait(preemptCtx); err != nil {
		t.Fatalf("first viewer wait after preemption = %v, output=%q", err, first.Output())
	}
	waitForViewerFrame(t, second)

	if gotPID := h.DaemonPID(); gotPID != daemonPID {
		t.Fatalf("daemon pid changed across preemption: got %d, want %d", gotPID, daemonPID)
	}
}

func waitForViewerFrame(t *testing.T, viewer *PTYProcess) {
	t.Helper()
	waitForCondition(t, 10*time.Second, func() error {
		out := viewer.Output()
		if strings.Contains(out, "\x1b_Ga=T,") {
			return nil
		}
		return fmt.Errorf("viewer has not rendered a Kitty frame yet (captured %d bytes)", len(out))
	})
}

func TestConnectBinaryHandshakeAndControlExchange(t *testing.T) {
	h := NewHarness(t, testBinaryPath)
	proc := startConnectPipes(t, h)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	serverHello, err := transport.ClientHandshake(ctx, proc, protocol.ClientHello{
		Version: protocol.Version,
		Codecs:  []string{"vp8", "h264"},
	})
	if err != nil {
		t.Fatalf("ClientHandshake() error = %v", err)
	}
	if serverHello.Codec != "vp8" {
		t.Fatalf("negotiated codec = %q, want vp8", serverHello.Codec)
	}

	sess := transport.NewStreamSession(proc.stdout, proc.stdin, nil)
	msg, err := sess.RecvControl(ctx)
	if err != nil {
		t.Fatalf("RecvControl() error = %v", err)
	}
	if msg.Type != protocol.MessageTypeWorkspaceState {
		t.Fatalf("initial control type = %q, want %q", msg.Type, protocol.MessageTypeWorkspaceState)
	}

	if err := sess.SendControl(ctx, protocol.ControlMessage{
		Type:   protocol.MessageTypeResize,
		Resize: &protocol.ResizeEvent{Width: 1280, Height: 720},
	}); err != nil {
		t.Fatalf("SendControl() error = %v", err)
	}

	_ = proc.stdin.Close()
	if err := proc.cmd.Wait(); err != nil {
		t.Fatalf("connect exit error = %v", err)
	}
	if h.DaemonPID() <= 0 {
		t.Fatalf("expected autostarted host daemon to remain alive after connect exits")
	}
}

func TestE2EFirstFrameRenderColorBlocksOverPTY(t *testing.T) {
	pageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!doctype html>
<html>
<body style="margin:0;display:flex;width:100vw;height:100vh;overflow:hidden;">
  <div style="width:50vw;height:100vh;background:#e02020;"></div>
  <div style="width:50vw;height:100vh;background:#2040e0;"></div>
</body>
</html>`))
	}))
	defer pageSrv.Close()

	for _, codec := range []string{"h264", "vp8"} {
		t.Run(codec, func(t *testing.T) {
			runSplitColorBlockE2E(t, pageSrv.URL, codec)
		})
	}
}

func runSplitColorBlockE2E(t *testing.T, pageURL, codec string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	h := NewHarness(t, testBinaryPath)
	serveCmd, err := h.StartServe("--initial-url", pageURL, "--codec", codec)
	if err != nil {
		t.Fatalf("StartServe() error = %v", err)
	}
	t.Cleanup(func() {
		h.StopDaemon()
		_ = serveCmd.Wait()
	})
	if err := h.WaitForSocket(ctx, 15*time.Second); err != nil {
		t.Fatalf("WaitForSocket() error = %v", err)
	}

	viewer, err := h.StartAttach(ctx, pty.Winsize{Rows: 30, Cols: 100, X: 1000, Y: 600}, "--codec", codec)
	if err != nil {
		t.Fatalf("StartAttach() error = %v", err)
	}
	defer viewer.Close()

	waitForSplitRedBlueKittyFrame(t, viewer)

	if err := viewer.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("Signal(SIGTERM) error = %v", err)
	}
	waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
	defer waitCancel()
	if err := viewer.Wait(waitCtx); err != nil {
		t.Fatalf("viewer exit error = %v", err)
	}
	if h.DaemonPID() <= 0 {
		t.Fatal("expected host daemon to remain alive after viewer disconnects")
	}
}

func waitForSplitRedBlueKittyFrame(t *testing.T, viewer *PTYProcess) {
	t.Helper()
	waitForCondition(t, 15*time.Second, func() error {
		out := viewer.Output()
		if !strings.Contains(out, "\x1b[?2026h") || !strings.Contains(out, "\x1b[?2026l") {
			return fmt.Errorf("missing synchronized output wrapper (captured %d bytes)", len(out))
		}
		frames := extractDecodedKittyFrames(out)
		if len(frames) == 0 {
			return fmt.Errorf("no complete Kitty Graphics frames decoded yet (captured %d bytes)", len(out))
		}
		for _, f := range frames {
			if matchesSplitRedBlue(f) {
				return nil
			}
		}
		last := frames[len(frames)-1]
		left := samplePixel(last, image.Pt(last.width/4, last.height/2))
		right := samplePixel(last, image.Pt((last.width*3)/4, last.height/2))
		return fmt.Errorf("decoded %dx%d frame did not match red/blue split: left=%v right=%v",
			last.width, last.height, left, right)
	})
}

type decodedKittyFrame struct {
	width  int
	height int
	rgba   []byte
}

func extractDecodedKittyFrames(stream string) []decodedKittyFrame {
	var frames []decodedKittyFrame
	rest := stream
	var w, h int
	var b64 strings.Builder
	inFrame := false

	for {
		_, after, ok := strings.Cut(rest, "\x1b_G")
		if !ok {
			break
		}
		body, tail, ok := strings.Cut(after, "\x1b\\")
		if !ok {
			break
		}
		rest = tail

		ctrl, payload, _ := strings.Cut(body, ";")
		params := make(map[string]string)
		for kv := range strings.SplitSeq(ctrl, ",") {
			if k, v, ok := strings.Cut(kv, "="); ok {
				params[k] = v
			}
		}
		if params["a"] == "T" && params["f"] == "32" && params["t"] == "d" && params["o"] == "z" {
			w, _ = strconv.Atoi(params["s"])
			h, _ = strconv.Atoi(params["v"])
			b64.Reset()
			inFrame = true
		}
		if !inFrame {
			continue
		}
		b64.WriteString(payload)
		if params["m"] == "0" {
			inFrame = false
			rgba, err := inflateBase64Zlib(b64.String())
			if err == nil && w > 0 && h > 0 && len(rgba) == w*h*4 {
				frames = append(frames, decodedKittyFrame{width: w, height: h, rgba: rgba})
			}
		}
	}
	return frames
}

func inflateBase64Zlib(encoded string) ([]byte, error) {
	compressed, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, err
	}
	zr, err := zlib.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	return io.ReadAll(zr)
}

func matchesSplitRedBlue(f decodedKittyFrame) bool {
	left := samplePixel(f, image.Pt(f.width/4, f.height/2))
	right := samplePixel(f, image.Pt((f.width*3)/4, f.height/2))
	leftRed := left.R > 170 && left.G < 80 && left.B < 80
	rightBlue := right.R < 80 && right.G < 110 && right.B > 170
	return leftRed && rightBlue
}

func samplePixel(f decodedKittyFrame, pt image.Point) color.RGBA {
	idx := (pt.Y*f.width + pt.X) * 4
	if idx < 0 || idx+3 >= len(f.rgba) {
		return color.RGBA{}
	}
	return color.RGBA{R: f.rgba[idx], G: f.rgba[idx+1], B: f.rgba[idx+2], A: f.rgba[idx+3]}
}

type connectPipes struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
}

func (p *connectPipes) Read(b []byte) (int, error) {
	return p.stdout.Read(b)
}

func (p *connectPipes) Write(b []byte) (int, error) {
	return p.stdin.Write(b)
}

func startConnectPipes(t *testing.T, h *Harness) *connectPipes {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), h.BinaryPath, "connect", "--socket", h.SocketPath)
	cmd.Env = h.Env()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe() error = %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe() error = %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("cmd.Start() error = %v", err)
	}
	return &connectPipes{cmd: cmd, stdin: stdin, stdout: stdout}
}

func waitForDaemonPID(t *testing.T, h *Harness) int {
	t.Helper()

	var pid int
	waitForCondition(t, 5*time.Second, func() error {
		pid = h.DaemonPID()
		if pid > 0 {
			return nil
		}
		return fmt.Errorf("expected detached host daemon to autostart for %s", h.SocketPath)
	})
	return pid
}

func verifyDaemonAcceptsSession(t *testing.T, sockPath string) {
	t.Helper()

	conn, err := net.DialTimeout("unix", sockPath, 2*time.Second)
	if err != nil {
		t.Fatalf("redial daemon socket %s: %v", sockPath, err)
	}
	defer conn.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	hello, err := transport.ClientHandshake(ctx, conn, protocol.ClientHello{
		Version: protocol.Version,
		Codecs:  []string{"h264"},
	})
	if err != nil {
		t.Fatalf("reconnect ClientHandshake() error = %v", err)
	}
	if hello.Codec != "h264" {
		t.Fatalf("reconnect codec = %q, want h264", hello.Codec)
	}

	sess := transport.NewStreamSession(conn, conn, conn)
	defer sess.Close()

	msg, err := sess.RecvControl(ctx)
	if err != nil {
		t.Fatalf("reconnect RecvControl() error = %v", err)
	}
	if msg.Type != protocol.MessageTypeWorkspaceState {
		t.Fatalf("reconnect initial control type = %q, want %q", msg.Type, protocol.MessageTypeWorkspaceState)
	}
}

func waitForCondition(t *testing.T, timeout time.Duration, check func() error) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		lastErr = check()
		if lastErr == nil {
			return
		}
		time.Sleep(defaultPollInterval)
	}
	if err := check(); err != nil {
		t.Fatal(err)
	}
}
