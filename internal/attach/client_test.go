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
