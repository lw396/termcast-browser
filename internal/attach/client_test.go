package attach_test

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/attach"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/serve"
	"github.com/lw396/termcast-browser/internal/term"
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

	t.Setenv("XDG_DATA_HOME", filepath.Join(t.TempDir(), "xdg-data"))
	t.Setenv("TERMCAST_CDP_ADDR", "127.0.0.1:0")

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

func TestAttachStreamsBrowserToKittyOutputWithSeams(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome + ffmpeg attach integration test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	pageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!doctype html><html><body style="margin:0;background:#2040e0;"></body></html>`))
	}))
	defer pageSrv.Close()

	env := newAttachTestEnv(t, ctx)
	startBrowserDaemonForAttach(t, ctx, env.sockPath, pageSrv.URL)

	out := &syncBuffer{}
	runCtx, runCancel := context.WithCancel(ctx)
	client := attach.NewClient(attach.Config{
		Host:       "local-test-host",
		SSHBin:     env.sshHelper,
		RemoteBin:  env.binPath,
		SocketPath: env.sockPath,
		Codec:      media.CodecVP8,
		Stdout:     out,
	})
	t.Cleanup(func() { _ = client.Close() })

	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(runCtx) }()

	waitForMatchingKittyBlueFrame(t, out)
	runCancel()
	if err := <-runDone; err != nil {
		t.Fatalf("client.Run() shutdown error = %v", err)
	}
}

func TestAttachProbesAndRendersSHMFrameViaTerminalSeam(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess build test in short mode")
	}
	if _, err := os.Stat("/dev/shm"); err != nil {
		t.Skip("/dev/shm unavailable on this platform")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	env := newAttachTestEnv(t, ctx)
	startSolidBlueVideoDaemon(t, ctx, env.sockPath)

	termInR, termInW := io.Pipe()
	termOutR, termOutW := io.Pipe()
	defer termInR.Close()
	defer termInW.Close()
	defer termOutR.Close()
	defer termOutW.Close()

	runCtx, runCancel := context.WithCancel(ctx)
	client := attach.NewClient(attach.Config{
		Host:       "local-test-host",
		SSHBin:     env.sshHelper,
		RemoteBin:  env.binPath,
		SocketPath: env.sockPath,
		Codec:      media.CodecVP8,
		Stdin:      termInR,
		Stdout:     termOutW,
	})
	t.Cleanup(func() { _ = client.Close() })

	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(runCtx) }()

	shmName := driveVirtualSHMTerminalForBlueFrame(t, termOutR, termInW)
	go func() { _, _ = io.Copy(io.Discard, termOutR) }()

	runCancel()
	if err := <-runDone; err != nil {
		t.Fatalf("client.Run() shutdown error = %v", err)
	}

	shmPath := filepath.Join("/dev/shm", strings.TrimPrefix(shmName, "/"))
	if _, err := os.Stat(shmPath); !os.IsNotExist(err) {
		t.Fatalf("shm %s leaked after attach exit, err = %v", shmPath, err)
	}
}

func startSolidBlueVideoDaemon(t *testing.T, ctx context.Context, sockPath string) {
	t.Helper()
	daemon, err := serve.NewDaemon(serve.DaemonConfig{
		SocketPath: sockPath,
		OnSession: func(sessCtx context.Context, vs *serve.ViewingSession) error {
			return streamSolidBlueFrames(sessCtx, vs)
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
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for test daemon")
	}
}

func streamSolidBlueFrames(ctx context.Context, vs *serve.ViewingSession) error {
	enc, err := media.NewFFmpegEncoder(media.EncoderConfig{
		Codec:  media.Codec(vs.ServerHello.Codec),
		Width:  64,
		Height: 48,
		FPS:    15,
	})
	if err != nil {
		return err
	}
	defer enc.Close()

	rgba := make([]byte, 64*48*4)
	for i := 0; i < len(rgba); i += 4 {
		rgba[i] = 20
		rgba[i+1] = 50
		rgba[i+2] = 230
		rgba[i+3] = 255
	}

	ticker := time.NewTicker(40 * time.Millisecond)
	defer ticker.Stop()

	for seq := range 100 {
		pkt, err := enc.Encode(&media.Frame{
			Width:     64,
			Height:    48,
			Stride:    64 * 4,
			Format:    media.PixelFormatRGBA,
			Data:      rgba,
			Timestamp: time.Duration(seq) * 40 * time.Millisecond,
		})
		if err != nil {
			return err
		}
		if pkt != nil {
			if err := vs.Session.SendVideo(ctx, transport.VideoPacket{
				Codec:     string(pkt.Codec),
				Data:      pkt.Data,
				Timestamp: pkt.Timestamp,
				KeyFrame:  pkt.KeyFrame,
			}); err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
	return nil
}

func driveVirtualSHMTerminalForBlueFrame(t *testing.T, out io.Reader, in io.Writer) string {
	t.Helper()
	var buf bytes.Buffer
	tmp := make([]byte, 4096)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		n, err := out.Read(tmp)
		if n > 0 {
			buf.Write(tmp[:n])
			for {
				s := buf.String()
				_, after, ok := strings.Cut(s, "\x1b_G")
				if !ok {
					break
				}
				body, tail, ok := strings.Cut(after, "\x1b\\")
				if !ok {
					break
				}
				buf.Reset()
				buf.WriteString(tail)

				ctrl, payload, _ := strings.Cut(body, ";")
				params := make(map[string]string)
				for kv := range strings.SplitSeq(ctrl, ",") {
					if k, v, found := strings.Cut(kv, "="); found {
						params[k] = v
					}
				}
				if params["a"] == "q" && params["t"] == "s" {
					_, _ = io.WriteString(in, "\x1b_Gi="+params["i"]+";OK\x1b\\")
					continue
				}
				if params["a"] == "T" && params["t"] == "s" {
					nameBytes, decErr := base64.StdEncoding.DecodeString(payload)
					if decErr != nil {
						t.Fatalf("decode shm name: %v", decErr)
					}
					shmName := string(nameBytes)
					shmPath := filepath.Join("/dev/shm", strings.TrimPrefix(shmName, "/"))
					rgba, readErr := os.ReadFile(shmPath)
					if readErr != nil {
						t.Fatalf("ReadFile(%s) error = %v", shmPath, readErr)
					}
					if len(rgba) >= 4 && rgba[0] < 80 && rgba[1] < 110 && rgba[2] > 170 {
						return shmName
					}
				}
			}
		}
		if err != nil {
			t.Fatalf("virtual terminal read error before SHM frame: %v", err)
		}
	}
	t.Fatal("timed out waiting for t=s blue frame from attach")
	return ""
}

func startBrowserDaemonForAttach(t *testing.T, ctx context.Context, sockPath, pageURL string) {
	t.Helper()
	daemon, err := serve.NewDaemon(serve.DaemonConfig{
		SocketPath:    sockPath,
		CDPProxyAddr:  "127.0.0.1:0",
		UserDataDir:   filepath.Join(t.TempDir(), "profile"),
		InitialURL:    pageURL,
		InitialWidth:  320,
		InitialHeight: 240,
	})
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}

	daemonCtx, daemonCancel := context.WithCancel(ctx)
	daemonDone := make(chan error, 1)
	go func() { daemonDone <- daemon.Run(daemonCtx) }()
	t.Cleanup(func() {
		daemonCancel()
		<-daemonDone
	})

	select {
	case <-daemon.Ready():
	case err := <-daemonDone:
		t.Fatalf("daemon exited before ready: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for Host Daemon")
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func waitForMatchingKittyBlueFrame(t *testing.T, out *syncBuffer) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		frames := decodeAllKittyFrames(out.String())
		for _, f := range frames {
			if f.width <= 0 || f.height <= 0 || len(f.rgba) != f.width*f.height*4 {
				continue
			}
			idx := ((f.height/2)*f.width + (f.width / 2)) * 4
			r, g, b := f.rgba[idx], f.rgba[idx+1], f.rgba[idx+2]
			if r < 80 && g < 110 && b > 170 {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for blue Kitty Graphics frame; captured %d bytes", len(out.String()))
}

type decodedKittyImage struct {
	width  int
	height int
	rgba   []byte
}

func decodeAllKittyFrames(stream string) []decodedKittyImage {
	var images []decodedKittyImage
	rest := stream
	var curW, curH int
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
		if params["a"] == "T" && params["t"] == "d" && params["o"] == "z" {
			curW, _ = strconv.Atoi(params["s"])
			curH, _ = strconv.Atoi(params["v"])
			b64.Reset()
			inFrame = true
		}
		if !inFrame {
			continue
		}
		b64.WriteString(payload)
		if params["m"] == "0" {
			inFrame = false
			if rgba, err := decompressKittyPayload(b64.String()); err == nil {
				images = append(images, decodedKittyImage{width: curW, height: curH, rgba: rgba})
			}
		}
	}
	return images
}

func decompressKittyPayload(b64 string) ([]byte, error) {
	compressed, err := base64.StdEncoding.DecodeString(b64)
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

func TestAttachInteractiveInputDynamicResizeAndCtrlBackslashExit(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome + ffmpeg interactive attach test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	page := newAttachInteractivePage(t)
	env := newAttachTestEnv(t, ctx)
	startBrowserDaemonForAttach(t, ctx, env.sockPath, page.url)

	inR, inW := io.Pipe()
	t.Cleanup(func() {
		_ = inW.Close()
		_ = inR.Close()
	})
	out := &syncBuffer{}
	winSrc := newFakeWinSizeSource(term.WinSize{Cols: 80, Rows: 24, WidthPx: 480, HeightPx: 320})

	client := attach.NewClient(attach.Config{
		Host:       "local-test-host",
		SSHBin:     env.sshHelper,
		RemoteBin:  env.binPath,
		SocketPath: env.sockPath,
		Codec:      media.CodecVP8,
		Stdin:      inR,
		Stdout:     out,
		WinSize:    winSrc,
	})
	t.Cleanup(func() { _ = client.Close() })

	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(ctx) }()

	page.waitFor(t, 10*time.Second, func(s attachPageState) bool {
		return s.width == 480 && s.height == 294
	})
	waitForKittyFrameSize(t, out, 480, 294)

	// Click button at cell (10, 4) -> canvas row 2 -> px (57, 20), then type "hi", Ctrl+C, and Esc.
	if _, err := io.WriteString(inW, "\x1b[<0;10;4M\x1b[<0;10;4m\x1b[104u\x1b[105u\x1b[99;5u\x1b[27u"); err != nil {
		t.Fatalf("write input error = %v", err)
	}
	page.waitFor(t, 5*time.Second, func(s attachPageState) bool {
		return s.clicks >= 1 && s.text == "hi" && s.ctrlC && s.escaped
	})

	winSrc.push(term.WinSize{Cols: 60, Rows: 20, WidthPx: 600, HeightPx: 400})
	page.waitFor(t, 5*time.Second, func(s attachPageState) bool {
		return s.width == 600 && s.height == 360
	})
	waitForKittyFrameSize(t, out, 600, 360)

	if _, err := io.WriteString(inW, "\x1b[92;5u"); err != nil {
		t.Fatalf("write Ctrl+\\ error = %v", err)
	}
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("client.Run() after Ctrl+\\ returned %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for client.Run() to exit after Ctrl+\\")
	}

	rendered := out.String()
	for _, want := range []string{"\x1b[?1049h", "\x1b[>31u", "\x1b[?1006h", "\x1b[?1049l", "\x1b[<u", "\x1b[?1006l"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("terminal output missing %q", want)
		}
	}
	if page.snapshot().ctrlBackslash {
		t.Fatal("Ctrl+\\ leaked to remote page")
	}
}

type fakeWinSizeSource struct {
	mu  sync.Mutex
	cur term.WinSize
	ch  chan term.WinSize
}

func newFakeWinSizeSource(initial term.WinSize) *fakeWinSizeSource {
	return &fakeWinSizeSource{cur: initial, ch: make(chan term.WinSize, 4)}
}

func (f *fakeWinSizeSource) Get() (term.WinSize, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cur, nil
}

func (f *fakeWinSizeSource) Watch(ctx context.Context) (<-chan term.WinSize, error) {
	out := make(chan term.WinSize, 4)
	go func() {
		defer close(out)
		for {
			select {
			case <-ctx.Done():
				return
			case ws := <-f.ch:
				select {
				case out <- ws:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out, nil
}

func (f *fakeWinSizeSource) push(ws term.WinSize) {
	f.mu.Lock()
	f.cur = ws
	f.mu.Unlock()
	f.ch <- ws
}

func waitForKittyFrameSize(t *testing.T, out *syncBuffer, wantW, wantH int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, f := range decodeAllKittyFrames(out.String()) {
			if f.width == wantW && f.height == wantH {
				return
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for Kitty frame %dx%d", wantW, wantH)
}

type attachPageState struct {
	clicks        int
	text          string
	ctrlC         bool
	escaped       bool
	ctrlBackslash bool
	width         int
	height        int
}

type attachInteractivePage struct {
	url string
	mu  sync.Mutex
	cur attachPageState
}

func newAttachInteractivePage(t *testing.T) *attachInteractivePage {
	t.Helper()
	page := &attachInteractivePage{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/report" {
			q := r.URL.Query()
			page.mu.Lock()
			page.cur.clicks, _ = strconv.Atoi(q.Get("clicks"))
			page.cur.text = q.Get("text")
			page.cur.ctrlC = q.Get("ctrlc") == "1"
			page.cur.escaped = q.Get("esc") == "1"
			page.cur.ctrlBackslash = q.Get("ctrlbs") == "1"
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
<button id="btn" style="position:fixed;left:0;top:0;width:240px;height:140px;">Click</button>
<input id="box" style="position:fixed;left:0;top:160px;width:240px;height:40px;" />
<script>
let clicks = 0, ctrlc = 0, esc = 0, ctrlbs = 0;
const box = document.getElementById('box');
function report() {
  const p = new URLSearchParams({
    clicks: String(clicks),
    text: box.value,
    ctrlc: String(ctrlc),
    esc: String(esc),
    ctrlbs: String(ctrlbs),
    w: String(window.innerWidth),
    h: String(window.innerHeight),
  });
  fetch('/report?' + p.toString());
}
document.getElementById('btn').addEventListener('click', () => { clicks++; box.focus(); report(); });
box.addEventListener('input', report);
window.addEventListener('keydown', (e) => {
  if (e.ctrlKey && e.key.toLowerCase() === 'c') { ctrlc = 1; report(); }
  if (e.key === 'Escape') { esc = 1; report(); }
  if (e.ctrlKey && e.key === '\\') { ctrlbs = 1; report(); }
});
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

func (p *attachInteractivePage) snapshot() attachPageState {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cur
}

func (p *attachInteractivePage) waitFor(t *testing.T, timeout time.Duration, pred func(attachPageState) bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if pred(p.snapshot()) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for attach page state, last = %+v", p.snapshot())
}

func TestAttachOpensTerminalBeforeProbeAndForwardsPrefetchedInput(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess build test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	gotKeyCh := make(chan protocol.KeyEvent, 4)
	env := newAttachTestEnv(t, ctx)
	startControlCaptureDaemon(t, ctx, env.sockPath, gotKeyCh)

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	t.Cleanup(func() {
		_ = inW.Close()
		_ = inR.Close()
		_ = outW.Close()
		_ = outR.Close()
	})

	runCtx, runCancel := context.WithCancel(ctx)
	client := attach.NewClient(attach.Config{
		Host:       "local-test-host",
		SSHBin:     env.sshHelper,
		RemoteBin:  env.binPath,
		SocketPath: env.sockPath,
		Codec:      media.CodecVP8,
		Stdin:      inR,
		Stdout:     outW,
	})
	t.Cleanup(func() { _ = client.Close() })

	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(runCtx) }()

	replyProbeWithPrefetchedKeys(t, outR, inW)
	go func() { _, _ = io.Copy(io.Discard, outR) }()

	select {
	case key := <-gotKeyCh:
		if key.Text != "a" || key.Action != protocol.KeyDown {
			t.Fatalf("first forwarded key = %+v, want KeyDown 'a'", key)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for prefetched keystroke to be forwarded")
	}

	runCancel()
	if err := <-runDone; err != nil {
		t.Fatalf("client.Run() shutdown error = %v", err)
	}
}

func startControlCaptureDaemon(t *testing.T, ctx context.Context, sockPath string, keyCh chan<- protocol.KeyEvent) {
	t.Helper()
	daemon, err := serve.NewDaemon(serve.DaemonConfig{
		SocketPath: sockPath,
		OnSession: func(sessCtx context.Context, vs *serve.ViewingSession) error {
			for {
				msg, err := vs.Session.RecvControl(sessCtx)
				if err != nil {
					return err
				}
				if msg.Type == protocol.MessageTypeKey && msg.Key != nil {
					keyCh <- *msg.Key
				}
			}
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
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for control capture daemon")
	}
}

func replyProbeWithPrefetchedKeys(t *testing.T, out io.Reader, in io.Writer) {
	t.Helper()
	var buf bytes.Buffer
	tmp := make([]byte, 4096)
	for {
		n, err := out.Read(tmp)
		if n > 0 {
			buf.Write(tmp[:n])
			s := buf.String()
			probeIdx := strings.Index(s, "\x1b_Ga=q,")
			if probeIdx < 0 {
				continue
			}
			enterIdx := strings.Index(s, "\x1b[?1049h")
			if enterIdx < 0 || enterIdx > probeIdx {
				t.Fatalf("expected alt-screen enter sequence before Kitty probe, got %q", s)
			}
			after := s[probeIdx+3:]
			body, _, ok := strings.Cut(after, "\x1b\\")
			if !ok {
				continue
			}
			ctrl, _, _ := strings.Cut(body, ";")
			id := ""
			for kv := range strings.SplitSeq(ctrl, ",") {
				if k, v, found := strings.Cut(kv, "="); found && k == "i" {
					id = v
				}
			}
			// Interleave early user keystroke 'a' (Kitty CSI 97u) alongside probe reply.
			if _, err := io.WriteString(in, "\x1b[97u\x1b_Gi="+id+";OK\x1b\\"); err != nil {
				t.Fatalf("write probe reply + early key error = %v", err)
			}
			return
		}
		if err != nil {
			t.Fatalf("read terminal output before probe: %v", err)
		}
	}
}

func TestAttachTopBarAddressNavigationMultiTabAndHistory(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome + ffmpeg topbar attach test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()

	var redClicks int
	var redMu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/clicked":
			redMu.Lock()
			redClicks++
			redMu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case "/green":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<!doctype html><html><head><title>Green Page</title></head><body style="margin:0;background:#20c840;"></body></html>`))
		case "/blue":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<!doctype html><html><head><title>Blue Page</title></head><body style="margin:0;background:#2040e0;"></body></html>`))
		default:
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<!doctype html><html><head><title>Red Page</title></head><body style="margin:0;background:#e02020;"><button id="b" style="position:fixed;left:0;top:0;width:300px;height:140px;opacity:0;" onclick="fetch('/clicked')">btn</button></body></html>`))
		}
	}))
	defer srv.Close()

	env := newAttachTestEnv(t, ctx)
	startBrowserDaemonForAttach(t, ctx, env.sockPath, srv.URL+"/red")

	inR, inW := io.Pipe()
	t.Cleanup(func() {
		_ = inW.Close()
		_ = inR.Close()
	})
	out := &syncBuffer{}
	winSrc := newFakeWinSizeSource(term.WinSize{Cols: 80, Rows: 24, WidthPx: 480, HeightPx: 320})

	client := attach.NewClient(attach.Config{
		Host:       "local-test-host",
		SSHBin:     env.sshHelper,
		RemoteBin:  env.binPath,
		SocketPath: env.sockPath,
		Codec:      media.CodecVP8,
		Stdin:      inR,
		Stdout:     out,
		WinSize:    winSrc,
	})
	t.Cleanup(func() { _ = client.Close() })

	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(ctx) }()

	waitForOutputContains(t, out, "\x1b[1;1H", "\x1b[2;1H", "\x1b[3;1H", "Red Page")
	waitForKittyCenterColor(t, out, func(r, g, b byte) bool {
		return r > 170 && g < 80 && b < 80
	})

	// Click top bar row 1 & row 2 (address bar), then cancel with Esc: must NOT click webpage button.
	_, _ = io.WriteString(inW, "\x1b[<0;2;1M\x1b[<0;2;1m\x1b[<0;20;2M\x1b[<0;20;2m\x1b[27u")
	time.Sleep(150 * time.Millisecond)
	redMu.Lock()
	leakedClicks := redClicks
	redMu.Unlock()
	if leakedClicks != 0 {
		t.Fatalf("top bar clicks leaked to underlying webpage: clicks = %d", leakedClicks)
	}

	// Ctrl+Shift+L -> type /green URL -> Enter.
	_, _ = io.WriteString(inW, "\x1b[108;6u"+srv.URL+"/green\r")
	waitForOutputContains(t, out, "Green Page")
	waitForKittyCenterColor(t, out, func(r, g, b byte) bool {
		return r < 80 && g > 150 && b < 100
	})

	// Click Back button (col 2, row 2).
	_, _ = io.WriteString(inW, "\x1b[<0;2;2M\x1b[<0;2;2m")
	waitForKittyCenterColor(t, out, func(r, g, b byte) bool {
		return r > 170 && g < 80 && b < 80
	})

	// Click Forward button (col 6, row 2).
	_, _ = io.WriteString(inW, "\x1b[<0;6;2M\x1b[<0;6;2m")
	waitForKittyCenterColor(t, out, func(r, g, b byte) bool {
		return r < 80 && g > 150 && b < 100
	})

	// Ctrl+Shift+T (new tab), then Ctrl+Shift+L -> /blue -> Enter.
	_, _ = io.WriteString(inW, "\x1b[116;6u")
	waitForOutputContains(t, out, "about:blank")
	_, _ = io.WriteString(inW, "\x1b[108;6u"+srv.URL+"/blue\r")
	waitForOutputContains(t, out, "Blue Page")
	waitForKittyCenterColor(t, out, func(r, g, b byte) bool {
		return r < 80 && g < 110 && b > 170
	})

	// Ctrl+Tab switches back to green tab.
	_, _ = io.WriteString(inW, "\x1b[9;5u")
	waitForKittyCenterColor(t, out, func(r, g, b byte) bool {
		return r < 80 && g > 150 && b < 100
	})

	// Enter address bar focus and press Ctrl+\ -> must still exit cleanly!
	_, _ = io.WriteString(inW, "\x1b[108;6u\x1b[92;5u")
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("client.Run() after Ctrl+\\ in address bar returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for client.Run() to exit after Ctrl+\\")
	}
}

func waitForOutputContains(t *testing.T, out *syncBuffer, wants ...string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		s := out.String()
		all := true
		for _, w := range wants {
			if !strings.Contains(s, w) {
				all = false
				break
			}
		}
		if all {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for output to contain %v", wants)
}

func waitForKittyCenterColor(t *testing.T, out *syncBuffer, match func(r, g, b byte) bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		frames := decodeAllKittyFrames(out.String())
		if len(frames) > 0 {
			f := frames[len(frames)-1]
			if f.width > 0 && f.height > 0 && len(f.rgba) == f.width*f.height*4 {
				idx := ((f.height/2)*f.width + (f.width / 2)) * 4
				if match(f.rgba[idx], f.rgba[idx+1], f.rgba[idx+2]) {
					return
				}
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for latest Kitty frame to match expected color")
}

func TestAttachAgentSpaceAspectFitLetterboxClickAndTakeoverPause(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess build test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	gotMouse := make(chan protocol.MouseEvent, 4)
	gotTakeover := make(chan protocol.TakeoverEvent, 4)
	env := newAttachTestEnv(t, ctx)

	daemon, err := serve.NewDaemon(serve.DaemonConfig{
		SocketPath: env.sockPath,
		OnSession: func(sessCtx context.Context, vs *serve.ViewingSession) error {
			return runFakeAgentSpaceSession(sessCtx, vs, gotMouse, gotTakeover)
		},
	})
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}
	dCtx, dCancel := context.WithCancel(ctx)
	dDone := make(chan error, 1)
	go func() { dDone <- daemon.Run(dCtx) }()
	t.Cleanup(func() { dCancel(); <-dDone })
	<-daemon.Ready()

	inR, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
	out := &syncBuffer{}
	// 60x20 terminal, 600x400 px -> cell 10x20, top bar 2 rows (40 px), canvas 600x360 px.
	// Agent page is 1200x600 -> aspect-fit into 600x360 => ContentW=600, ContentH=300, ContentY=30 (30px top/bottom bars).
	winSrc := newFakeWinSizeSource(term.WinSize{Cols: 60, Rows: 20, WidthPx: 600, HeightPx: 400})

	runCtx, runCancel := context.WithCancel(ctx)
	client := attach.NewClient(attach.Config{
		Host:       "local-test-host",
		SSHBin:     env.sshHelper,
		RemoteBin:  env.binPath,
		SocketPath: env.sockPath,
		Codec:      media.CodecVP8,
		Stdin:      inR,
		Stdout:     out,
		WinSize:    winSrc,
	})
	t.Cleanup(func() { _ = client.Close() })

	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(runCtx) }()

	waitForOutputContains(t, out, "[agent]", "[agent:LIVE]")
	// Verify rendered Kitty frame is letterboxed to 600x360 with black top/bottom bars and blue center.
	waitForLetterboxedBlueFrame(t, out, 600, 360)

	// Click in top letterbox bar (row 3 -> canvasY=10 < 30) then click content (col 47, row 6 -> canvas (465, 70) -> page (930, 80)).
	_, _ = io.WriteString(inW, "\x1b[<0;30;3M\x1b[<0;47;6M\x1b[<0;47;6m")
	select {
	case m := <-gotMouse:
		if m.Action != protocol.MouseDown || m.X < 929 || m.X > 931 || m.Y < 79 || m.Y > 81 {
			t.Fatalf("first forwarded MouseDown = (%.2f, %.2f) action=%s, want (930, 80) down", m.X, m.Y, m.Action)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for mapped Agent Space mouse click")
	}
	// Drain matching MouseUp.
	select {
	case <-gotMouse:
	case <-time.After(2 * time.Second):
	}

	// Resize to a wide short canvas (1000x300) -> horizontal pillarbox (ContentX=200, ContentW=600, ContentH=300).
	// Static Agent page must immediately re-render pillarboxed from cached frame and map clicks across ContentX=200.
	winSrc.push(term.WinSize{Cols: 100, Rows: 17, WidthPx: 1000, HeightPx: 340})
	waitForPillarboxedBlueFrame(t, out, 1000, 300)

	// Col 5 -> canvasX=45 (< 200 left pillarbox) dropped; Col 51, Row 10 -> canvas (505, 150) -> rel (305, 150) -> page (610, 300).
	_, _ = io.WriteString(inW, "\x1b[<0;5;10M\x1b[<0;51;10M\x1b[<0;51;10m")
	select {
	case m := <-gotMouse:
		if m.Action != protocol.MouseDown || m.X < 609 || m.X > 611 || m.Y < 299 || m.Y > 301 {
			t.Fatalf("pillarbox MouseDown = (%.2f, %.2f) action=%s, want (610, 300) down", m.X, m.Y, m.Action)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for pillarbox mapped Agent Space click")
	}

	// Resize back to 60 cols so row 2 pause badge click coordinates are predictable.
	winSrc.push(term.WinSize{Cols: 60, Rows: 20, WidthPx: 600, HeightPx: 400})
	waitForOutputContains(t, out, "[agent:LIVE]")

	// Press Ctrl+Shift+P -> must send TakeoverEvent{Space: "agent", Paused: true}.
	_, _ = io.WriteString(inW, "\x1b[112;6u")
	select {
	case tk := <-gotTakeover:
		if tk.Space != "agent" || !tk.Paused {
			t.Fatalf("first TakeoverEvent = %+v, want {agent true}", tk)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Ctrl+Shift+P TakeoverEvent")
	}
	waitForOutputContains(t, out, "[agent:PAUSED]")

	// Click Row 2 pause badge near right edge (col 55, row 2 on 60-col terminal) -> resumes agent.
	_, _ = io.WriteString(inW, "\x1b[<0;55;2M\x1b[<0;55;2m")
	select {
	case tk := <-gotTakeover:
		if tk.Space != "agent" || tk.Paused {
			t.Fatalf("second TakeoverEvent = %+v, want {agent false}", tk)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for topbar click resume TakeoverEvent")
	}
	waitForOutputContains(t, out, "[agent:LIVE]")

	runCancel()
	if err := <-runDone; err != nil {
		t.Fatalf("client.Run() shutdown error = %v", err)
	}
}

func runFakeAgentSpaceSession(
	ctx context.Context,
	vs *serve.ViewingSession,
	gotMouse chan<- protocol.MouseEvent,
	gotTakeover chan<- protocol.TakeoverEvent,
) error {
	state := protocol.WorkspaceState{
		FocusedPageID: "agent-1",
		Pages: []protocol.PageSummary{
			{PageID: "user-1", Space: "user", Kind: protocol.WorkspaceUser, Title: "Home", URL: "https://home.test"},
			{PageID: "agent-1", Space: "agent", Kind: protocol.WorkspaceAgent, Title: "Task", URL: "https://agent.test", Width: 1200, Height: 600},
		},
	}
	if err := vs.Session.SendControl(ctx, protocol.ControlMessage{
		Type:           protocol.MessageTypeWorkspaceState,
		WorkspaceState: &state,
	}); err != nil {
		return err
	}

	enc, err := media.NewFFmpegEncoder(media.EncoderConfig{
		Codec:  media.Codec(vs.ServerHello.Codec),
		Width:  1200,
		Height: 600,
		FPS:    15,
	})
	if err != nil {
		return err
	}
	defer enc.Close()

	rgba := make([]byte, 1200*600*4)
	for i := 0; i < len(rgba); i += 4 {
		rgba[i], rgba[i+1], rgba[i+2], rgba[i+3] = 20, 50, 230, 255
	}
	pkt, err := enc.Encode(&media.Frame{
		Width: 1200, Height: 600, Stride: 1200 * 4, Format: media.PixelFormatRGBA, Data: rgba,
	})
	if err != nil {
		return err
	}
	if err := vs.Session.SendVideo(ctx, transport.VideoPacket{
		Codec: string(pkt.Codec), Data: pkt.Data, Timestamp: pkt.Timestamp, KeyFrame: pkt.KeyFrame,
	}); err != nil {
		return err
	}

	for {
		msg, err := vs.Session.RecvControl(ctx)
		if err != nil {
			return err
		}
		if msg.Type == protocol.MessageTypeMouse && msg.Mouse != nil {
			gotMouse <- *msg.Mouse
		}
		if msg.Type == protocol.MessageTypeTakeover && msg.Takeover != nil {
			gotTakeover <- *msg.Takeover
			state.Pages[1].AgentPaused = msg.Takeover.Paused
			_ = vs.Session.SendControl(ctx, protocol.ControlMessage{
				Type:           protocol.MessageTypeWorkspaceState,
				WorkspaceState: &state,
			})
		}
	}
}

func waitForLetterboxedBlueFrame(t *testing.T, out *syncBuffer, wantW, wantH int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, f := range decodeAllKittyFrames(out.String()) {
			if f.width != wantW || f.height != wantH || len(f.rgba) != wantW*wantH*4 {
				continue
			}
			topIdx := (10*f.width + f.width/2) * 4
			midIdx := ((f.height/2)*f.width + f.width/2) * 4
			botIdx := ((f.height-10)*f.width + f.width/2) * 4
			topBlack := f.rgba[topIdx] < 15 && f.rgba[topIdx+1] < 15 && f.rgba[topIdx+2] < 15
			botBlack := f.rgba[botIdx] < 15 && f.rgba[botIdx+1] < 15 && f.rgba[botIdx+2] < 15
			midBlue := f.rgba[midIdx] < 80 && f.rgba[midIdx+1] < 110 && f.rgba[midIdx+2] > 170
			if topBlack && botBlack && midBlue {
				return
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %dx%d letterboxed blue Kitty frame", wantW, wantH)
}

func waitForPillarboxedBlueFrame(t *testing.T, out *syncBuffer, wantW, wantH int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, f := range decodeAllKittyFrames(out.String()) {
			if f.width != wantW || f.height != wantH || len(f.rgba) != wantW*wantH*4 {
				continue
			}
			leftIdx := ((f.height/2)*f.width + 20) * 4
			midIdx := ((f.height/2)*f.width + f.width/2) * 4
			rightIdx := ((f.height/2)*f.width + (f.width - 20)) * 4
			leftBlack := f.rgba[leftIdx] < 15 && f.rgba[leftIdx+1] < 15 && f.rgba[leftIdx+2] < 15
			rightBlack := f.rgba[rightIdx] < 15 && f.rgba[rightIdx+1] < 15 && f.rgba[rightIdx+2] < 15
			midBlue := f.rgba[midIdx] < 80 && f.rgba[midIdx+1] < 110 && f.rgba[midIdx+2] > 170
			if leftBlack && rightBlack && midBlue {
				return
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %dx%d pillarboxed blue Kitty frame", wantW, wantH)
}
