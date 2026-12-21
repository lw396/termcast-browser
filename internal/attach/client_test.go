package attach_test

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/attach"
	"github.com/lw396/termcast-browser/internal/config"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/serve"
	"github.com/lw396/termcast-browser/internal/term"
	"github.com/lw396/termcast-browser/internal/transport"
)

func TestAttachLocalModeNegotiatesRawWithoutSSHOrFFmpeg(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "local.sock")
	startRawSolidBlueDaemon(t, ctx, sockPath)

	out := &syncBuffer{}
	runCtx, runCancel := context.WithCancel(ctx)
	client := attach.NewClient(attach.Config{
		SSHBin:     "/nonexistent-ssh-must-not-run",
		SocketPath: sockPath,
		FFmpegBin:  "/nonexistent-ffmpeg-must-not-run",
		Stdout:     out,
		DialLocal: func(dialCtx context.Context) (io.ReadWriteCloser, error) {
			return serve.DialSocket(dialCtx, sockPath)
		},
	})
	t.Cleanup(func() { _ = client.Close() })

	hello, err := client.Connect(ctx)
	if err != nil {
		t.Fatalf("local client.Connect() error = %v", err)
	}
	if hello.Version != protocol.Version || hello.Codec != string(media.CodecRaw) || hello.IdleLossless {
		t.Fatalf("local ServerHello = %+v, want version=%d codec=raw idle_lossless=false", hello, protocol.Version)
	}

	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(runCtx) }()

	waitForMatchingKittyBlueFrame(t, out)
	runCancel()
	if err := <-runDone; err != nil {
		t.Fatalf("local client.Run() shutdown error = %v", err)
	}
}

func startRawSolidBlueDaemon(t *testing.T, ctx context.Context, sockPath string) {
	t.Helper()
	daemon, err := serve.NewDaemon(serve.DaemonConfig{
		SocketPath: sockPath,
		OnSession: func(sessCtx context.Context, vs *serve.ViewingSession) error {
			enc, err := media.NewEncoder(media.EncoderConfig{
				Codec:     media.Codec(vs.ServerHello.Codec),
				FFmpegBin: "/nonexistent-ffmpeg-must-not-run",
			})
			if err != nil {
				return err
			}
			defer enc.Close()

			rgba := makeSolidBlueRGBA(64, 48)
			pkt, err := enc.Encode(&media.Frame{
				Width: 64, Height: 48, Stride: 64 * 4, Format: media.PixelFormatRGBA,
				Data: rgba, Timestamp: 16 * time.Millisecond,
			})
			if err != nil {
				return err
			}
			if err := vs.Session.SendVideo(sessCtx, transport.VideoPacket{
				Codec: string(pkt.Codec), Data: pkt.Data, Timestamp: pkt.Timestamp, KeyFrame: pkt.KeyFrame,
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
		t.Fatal("timed out waiting for raw test daemon")
	}
}

func TestAttachRemoteModeDefaultCodecStaysH264(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess build test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	env := newAttachTestEnv(t, ctx)
	startTestDaemon(t, ctx, env.sockPath)

	client := attach.NewClient(attach.Config{
		Host:       "local-test-host",
		SSHBin:     env.sshHelper,
		RemoteBin:  env.binPath,
		SocketPath: env.sockPath,
	})
	t.Cleanup(func() { _ = client.Close() })

	hello, err := client.Connect(ctx)
	if err != nil {
		t.Fatalf("remote client.Connect() error = %v", err)
	}
	if hello.Version != protocol.Version || hello.Codec != string(media.CodecH264) {
		t.Fatalf("remote ServerHello = %+v, want version=%d codec=h264", hello, protocol.Version)
	}
}

func TestAttachLocalModePreemptsPreviousSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "preempt.sock")
	startTestDaemon(t, ctx, sockPath)

	c1 := attach.NewClient(attach.Config{SocketPath: sockPath})
	t.Cleanup(func() { _ = c1.Close() })
	hello1, err := c1.Connect(ctx)
	if err != nil {
		t.Fatalf("c1.Connect() error = %v", err)
	}
	if hello1.Codec != string(media.CodecRaw) {
		t.Fatalf("c1 ServerHello.Codec = %q, want raw", hello1.Codec)
	}
	assertInitialStateAndVideo(t, ctx, c1, initialExpect{pageID: "page-1", codec: "raw", seq: 1})

	c2 := attach.NewClient(attach.Config{SocketPath: sockPath})
	t.Cleanup(func() { _ = c2.Close() })
	if _, err := c2.Connect(ctx); err != nil {
		t.Fatalf("c2.Connect() error = %v", err)
	}
	assertInitialStateAndVideo(t, ctx, c2, initialExpect{pageID: "page-2", codec: "raw", seq: 2})
	assertClientPreempted(t, ctx, c1)
}

func TestAttachLocalModeFallsBackToCompressedWhenV1DaemonIgnoresRaw(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real ffmpeg fallback test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "v1-compat.sock")
	startV1OnlyVP8Daemon(t, ctx, sockPath)

	out := &syncBuffer{}
	runCtx, runCancel := context.WithCancel(ctx)
	client := attach.NewClient(attach.Config{
		SocketPath: sockPath,
		Stdout:     out,
	})
	t.Cleanup(func() { _ = client.Close() })

	hello, err := client.Connect(ctx)
	if err != nil {
		t.Fatalf("local client.Connect() to v1 daemon error = %v", err)
	}
	if hello.Version != protocol.Version || hello.Codec != string(media.CodecVP8) {
		t.Fatalf("v1 fallback ServerHello = %+v, want version=%d codec=vp8", hello, protocol.Version)
	}

	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(runCtx) }()

	waitForMatchingKittyBlueFrame(t, out)
	runCancel()
	if err := <-runDone; err != nil {
		t.Fatalf("client.Run() shutdown error = %v", err)
	}
}

func startV1OnlyVP8Daemon(t *testing.T, ctx context.Context, sockPath string) {
	t.Helper()
	ipc := serve.NewIPCServer(sockPath)
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- ipc.Serve(runCtx, func(connCtx context.Context, conn net.Conn) {
			res, err := transport.ServerHandshake(connCtx, conn, func(ch protocol.ClientHello) protocol.ServerHello {
				if !slices.Contains(ch.Codecs, "raw") || !slices.Contains(ch.Codecs, "vp8") {
					return protocol.ServerHello{Version: protocol.Version, Error: "missing expected fallback codecs"}
				}
				return protocol.ServerHello{Version: protocol.Version, Codec: string(media.CodecVP8)}
			})
			if err != nil {
				return
			}
			sess := transport.NewStreamSession(conn)
			defer sess.Close()
			_ = streamSolidBlueFrames(connCtx, &serve.ViewingSession{
				ClientHello: res.Client,
				ServerHello: res.Server,
				Session:     sess,
			})
		})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	select {
	case <-ipc.Ready():
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for v1 compat IPC server")
	}
}

func TestAttachEndToEndWithSSHBinSeam(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess build test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	env := newAttachTestEnv(t, ctx)
	startTestDaemon(t, ctx, env.sockPath)

	client1 := env.connectClient(t, ctx, media.CodecH264)
	assertInitialStateAndVideo(t, ctx, client1, initialExpect{pageID: "page-1", codec: "h264", seq: 1})
	assertMouseEcho(t, ctx, client1, protocol.MouseEvent{X: 120, Y: 80})

	client2 := env.connectClient(t, ctx, media.CodecVP8)
	assertInitialStateAndVideo(t, ctx, client2, initialExpect{pageID: "page-2", codec: "vp8", seq: 2})
	assertClientPreempted(t, ctx, client1)
	_ = client1.Close()

	if err := client2.Close(); err != nil {
		t.Fatalf("client2.Close() error = %v", err)
	}

	client3 := env.connectClient(t, ctx, media.CodecH264)
	assertInitialStateAndVideo(t, ctx, client3, initialExpect{pageID: "page-3", codec: "h264", seq: 3})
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
	t.Cleanup(func() { _ = inW.Close(); _ = inR.Close(); _ = outW.Close(); _ = outR.Close() })

	runCtx, runCancel := context.WithCancel(ctx)
	client := attach.NewClient(attach.Config{
		Host: "local-test-host", SSHBin: env.sshHelper, RemoteBin: env.binPath,
		SocketPath: env.sockPath, Codec: media.CodecVP8, Stdin: inR, Stdout: outW,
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
		Codec: media.Codec(vs.ServerHello.Codec), Width: 64, Height: 48, FPS: 15,
	})
	if err != nil {
		return err
	}
	defer enc.Close()

	rgba := makeSolidBlueRGBA(64, 48)
	ticker := time.NewTicker(40 * time.Millisecond)
	defer ticker.Stop()

	for seq := range 100 {
		pkt, err := enc.Encode(&media.Frame{
			Width: 64, Height: 48, Stride: 64 * 4, Format: media.PixelFormatRGBA,
			Data: rgba, Timestamp: time.Duration(seq) * 40 * time.Millisecond,
		})
		if err != nil {
			return err
		}
		if pkt != nil {
			if err := vs.Session.SendVideo(ctx, transport.VideoPacket{
				Codec: string(pkt.Codec), Data: pkt.Data, Timestamp: pkt.Timestamp, KeyFrame: pkt.KeyFrame,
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

func makeSolidBlueRGBA(width, height int) []byte {
	rgba := make([]byte, width*height*4)
	for i := 0; i < len(rgba); i += 4 {
		rgba[i], rgba[i+1], rgba[i+2], rgba[i+3] = 20, 50, 230, 255
	}
	return rgba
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
			if shmName := consumeSHMSequences(t, &buf, in); shmName != "" {
				return shmName
			}
		}
		if err != nil {
			t.Fatalf("virtual terminal read error before SHM frame: %v", err)
		}
	}
	t.Fatal("timed out waiting for t=s blue frame from attach")
	return ""
}

func consumeSHMSequences(t *testing.T, buf *bytes.Buffer, in io.Writer) string {
	t.Helper()
	for {
		_, after, ok := strings.Cut(buf.String(), "\x1b_G")
		if !ok {
			return ""
		}
		body, tail, ok := strings.Cut(after, "\x1b\\")
		if !ok {
			return ""
		}
		buf.Reset()
		buf.WriteString(tail)

		ctrl, payload, _ := strings.Cut(body, ";")
		params := parseKittyParams(ctrl)
		if params["a"] == "q" && params["t"] == "s" {
			_, _ = io.WriteString(in, "\x1b_Gi="+params["i"]+";OK\x1b\\")
			continue
		}
		if params["a"] == "T" && params["t"] == "s" {
			if shmName := readBlueSHMName(t, payload); shmName != "" {
				return shmName
			}
		}
	}
}

func parseKittyParams(ctrl string) map[string]string {
	params := make(map[string]string)
	for kv := range strings.SplitSeq(ctrl, ",") {
		if k, v, found := strings.Cut(kv, "="); found {
			params[k] = v
		}
	}
	return params
}

func readBlueSHMName(t *testing.T, payload string) string {
	t.Helper()
	nameBytes, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		t.Fatalf("decode shm name: %v", err)
	}
	shmName := string(nameBytes)
	shmPath := filepath.Join("/dev/shm", strings.TrimPrefix(shmName, "/"))
	rgba, err := os.ReadFile(shmPath)
	if err != nil {
		t.Fatalf("ReadFile(%s) error = %v", shmPath, err)
	}
	if len(rgba) >= 4 && rgba[0] < 80 && rgba[1] < 110 && rgba[2] > 170 {
		return shmName
	}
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

func (b *syncBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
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
	var curFmt string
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
			curFmt = params["f"]
			b64.Reset()
			inFrame = true
		}
		if !inFrame {
			continue
		}
		b64.WriteString(payload)
		if params["m"] == "0" {
			inFrame = false
			if raw, err := decompressKittyPayload(b64.String()); err == nil {
				if rgba, ok := kittyPixelsToRGBA(curFmt, curW*curH, raw); ok {
					images = append(images, decodedKittyImage{width: curW, height: curH, rgba: rgba})
				}
			}
		}
	}
	return images
}

func kittyPixelsToRGBA(format string, pixels int, raw []byte) ([]byte, bool) {
	if pixels <= 0 {
		return nil, false
	}
	if format == "32" {
		return raw, len(raw) == pixels*4
	}
	if format != "24" || len(raw) != pixels*3 {
		return nil, false
	}
	rgba := make([]byte, pixels*4)
	for i, j := 0, 0; i < len(raw); i, j = i+3, j+4 {
		rgba[j] = raw[i]
		rgba[j+1] = raw[i+1]
		rgba[j+2] = raw[i+2]
		rgba[j+3] = 255
	}
	return rgba, true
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

type initialExpect struct {
	pageID string
	codec  string
	seq    byte
}

func assertInitialStateAndVideo(t *testing.T, ctx context.Context, client *attach.Client, want initialExpect) {
	t.Helper()
	state, err := client.Session().RecvControl(ctx)
	if err != nil || state.WorkspaceState == nil || state.WorkspaceState.FocusedPageID != want.pageID {
		t.Fatalf("WorkspaceState = %+v, err = %v, want %q", state, err, want.pageID)
	}

	pkt, err := client.Session().RecvVideo(ctx)
	if err != nil {
		t.Fatalf("RecvVideo() error = %v", err)
	}
	wantData := []byte{0x00, 0x00, 0x00, 0x01, want.seq}
	if pkt.Codec != want.codec || !pkt.KeyFrame || !bytes.Equal(pkt.Data, wantData) {
		t.Fatalf("VideoPacket = %+v, want codec=%s data=%x", pkt, want.codec, wantData)
	}
}

func assertMouseEcho(t *testing.T, ctx context.Context, client *attach.Client, pos protocol.MouseEvent) {
	t.Helper()
	msg := protocol.ControlMessage{
		Type:  protocol.MessageTypeMouse,
		Mouse: &protocol.MouseEvent{Action: protocol.MouseDown, Button: protocol.MouseButtonLeft, X: pos.X, Y: pos.Y},
	}
	if err := client.Session().SendControl(ctx, msg); err != nil {
		t.Fatalf("SendControl() error = %v", err)
	}
	echo, err := client.Session().RecvControl(ctx)
	if err != nil || echo.Mouse == nil || echo.Mouse.X != pos.X || echo.Mouse.Y != pos.Y {
		t.Fatalf("echoed control = %+v, err = %v", echo, err)
	}
}

func assertClientPreempted(t *testing.T, ctx context.Context, client *attach.Client) {
	t.Helper()
	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	msg, err := client.Session().RecvControl(readCtx)
	if err != nil {
		t.Fatalf("RecvControl() on preempted client error = %v, want %q", err, protocol.MessageTypeSessionPreempted)
	}
	if msg.Type != protocol.MessageTypeSessionPreempted {
		t.Fatalf("RecvControl() on preempted client = %q, want %q", msg.Type, protocol.MessageTypeSessionPreempted)
	}
	if msg2, err := client.Session().RecvControl(readCtx); err == nil {
		t.Fatalf("expected session close after session_preempted, got %+v", msg2)
	}
}

var (
	sharedBinOnce sync.Once
	sharedBinDir  string
	sharedBinPath string
	sharedBinErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if sharedBinDir != "" {
		_ = os.RemoveAll(sharedBinDir)
	}
	os.Exit(code)
}

func buildTermcastBinary(t *testing.T, ctx context.Context, _ string) string {
	t.Helper()
	sharedBinOnce.Do(func() {
		dir, err := os.MkdirTemp("", "termcast-attach-test-*")
		if err != nil {
			sharedBinErr = err
			return
		}
		sharedBinDir = dir
		binPath := filepath.Join(dir, "termcast-browser")
		cmd := exec.CommandContext(ctx, "go", "build", "-o", binPath, "../..")
		if out, err := cmd.CombinedOutput(); err != nil {
			sharedBinErr = fmt.Errorf("go build failed: %w\n%s", err, out)
			return
		}
		sharedBinPath = binPath
	})
	if sharedBinErr != nil {
		t.Fatalf("%v", sharedBinErr)
	}
	return sharedBinPath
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
exec /bin/sh -c "exec $*"
`
	if err := os.WriteFile(helperPath, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile(local-ssh.sh) error = %v", err)
	}
	return helperPath
}

type runningAttachClient struct {
	inW     *io.PipeWriter
	out     *syncBuffer
	winSrc  *fakeWinSizeSource
	runDone <-chan error
}

func startRunningAttachClient(t *testing.T, ctx context.Context, env attachTestEnv, initialWS term.WinSize) runningAttachClient {
	t.Helper()
	inR, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
	out := &syncBuffer{}
	winSrc := newFakeWinSizeSource(initialWS)
	client := attach.NewClient(attach.Config{
		Host: "local-test-host", SSHBin: env.sshHelper, RemoteBin: env.binPath,
		SocketPath: env.sockPath, Codec: media.CodecVP8, Stdin: inR, Stdout: out, WinSize: winSrc,
	})
	t.Cleanup(func() { _ = client.Close() })

	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(ctx) }()
	return runningAttachClient{inW: inW, out: out, winSrc: winSrc, runDone: runDone}
}

func waitForRunExit(t *testing.T, runDone <-chan error, label string) {
	t.Helper()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("client.Run() after %s returned %v, want nil", label, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for client.Run() to exit after %s", label)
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

func isRedRGB(r, g, b byte) bool   { return r > 170 && g < 80 && b < 80 }
func isGreenRGB(r, g, b byte) bool { return r < 80 && g > 150 && b < 100 }
func isBlueRGB(r, g, b byte) bool  { return r < 80 && g < 110 && b > 170 }

type outputExpect struct {
	out    *syncBuffer
	offset int
	wants  []string
}

func waitForOutputContains(t *testing.T, out *syncBuffer, wants ...string) {
	t.Helper()
	waitForOutputAfter(t, outputExpect{out: out, wants: wants})
}

func waitForOutputAfter(t *testing.T, exp outputExpect) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		s := exp.out.String()
		if exp.offset <= len(s) {
			tail := s[exp.offset:]
			all := true
			for _, w := range exp.wants {
				if !strings.Contains(tail, w) {
					all = false
					break
				}
			}
			if all {
				return
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for output after offset %d to contain %v", exp.offset, exp.wants)
}

func TestAttachBeforeConnectRunsBeforeDialAndTerminalOpen(t *testing.T) {
	out := &syncBuffer{}
	dialed := false
	wantErr := errors.New("bootstrap failed")

	err := attach.Run(t.Context(), attach.Config{
		Stdout: out,
		BeforeConnect: func(ctx context.Context) error {
			return wantErr
		},
		DialLocal: func(ctx context.Context) (io.ReadWriteCloser, error) {
			dialed = true
			return nil, errors.New("should not dial")
		},
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("attach.Run() error = %v, want %v", err, wantErr)
	}
	if dialed {
		t.Fatal("DialLocal should not be called when BeforeConnect fails")
	}
	if strings.Contains(out.String(), "\x1b[?1049h") {
		t.Fatalf("Alt Screen should not open when BeforeConnect fails, out=%q", out.String())
	}
}

func waitForProbeOutput(t *testing.T, out *syncBuffer) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(out.String(), "\x1b[?2026l") {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for initial topbar render, output=%q", out.String())
}

func TestAttachConfiguredGraphicsModeOverridesProbedMode(t *testing.T) {
	if _, err := os.Stat("/dev/shm"); err != nil {
		t.Skip("/dev/shm unavailable on this platform")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "gfx-override.sock")
	startRawSolidBlueDaemon(t, ctx, sockPath)

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = inR.Close(); _ = outW.Close(); _ = outR.Close() })

	prefs := config.Defaults()
	prefs.GraphicsMode = config.GraphicsModeInline

	runCtx, runCancel := context.WithCancel(ctx)
	client := attach.NewClient(attach.Config{
		SocketPath:   sockPath,
		ConfigPath:   filepath.Join(t.TempDir(), "config.json"),
		Preferences:  prefs,
		GraphicsMode: term.GraphicsModeInline,
		Quality:      prefs.Quality,
		Stdin:        inR,
		Stdout:       outW,
		DialLocal: func(dialCtx context.Context) (io.ReadWriteCloser, error) {
			return serve.DialSocket(dialCtx, sockPath)
		},
	})
	t.Cleanup(func() { _ = client.Close() })

	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(runCtx) }()

	captured := &syncBuffer{}
	go func() {
		var pending bytes.Buffer
		tmp := make([]byte, 4096)
		for {
			n, err := outR.Read(tmp)
			if n > 0 {
				_, _ = captured.Write(tmp[:n])
				pending.Write(tmp[:n])
				replySHMProbeOK(&pending, inW)
			}
			if err != nil {
				return
			}
		}
	}()

	waitForMatchingKittyBlueFrame(t, captured)
	if hasKittyTransferMedium(captured.String(), "s") {
		t.Fatalf("expected inline graphics mode override, but saw SHM transfer (t=s) in output")
	}

	runCancel()
	if err := <-runDone; err != nil {
		t.Fatalf("client.Run() shutdown error = %v", err)
	}
}

func hasKittyTransferMedium(stream, medium string) bool {
	rest := stream
	for {
		_, after, ok := strings.Cut(rest, "\x1b_G")
		if !ok {
			return false
		}
		body, tail, ok := strings.Cut(after, "\x1b\\")
		if !ok {
			return false
		}
		rest = tail
		ctrl, _, _ := strings.Cut(body, ";")
		params := parseKittyParams(ctrl)
		if params["a"] == "T" && params["t"] == medium {
			return true
		}
	}
}

func replySHMProbeOK(buf *bytes.Buffer, in io.Writer) {
	for {
		_, after, ok := strings.Cut(buf.String(), "\x1b_G")
		if !ok {
			return
		}
		body, tail, ok := strings.Cut(after, "\x1b\\")
		if !ok {
			return
		}
		buf.Reset()
		buf.WriteString(tail)

		ctrl, _, _ := strings.Cut(body, ";")
		params := parseKittyParams(ctrl)
		if params["a"] == "q" && params["t"] == "s" {
			_, _ = io.WriteString(in, "\x1b_Gi="+params["i"]+";OK\x1b\\")
		}
	}
}

func TestAttachTileDiffHandshakeDecodeAndPLIRecovery(t *testing.T) {
	if _, err := media.DiscoverFFmpeg(); err != nil {
		t.Skipf("ffmpeg unavailable: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	bg := color.RGBA{R: 20, G: 40, B: 200, A: 255}
	spot := color.RGBA{R: 230, G: 25, B: 75, A: 255}
	pngImg := image.NewRGBA(image.Rect(0, 0, 128, 128))
	for y := range 128 {
		for x := range 128 {
			pngImg.SetRGBA(x, y, bg)
		}
	}
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, pngImg); err != nil {
		t.Fatalf("png.Encode() error = %v", err)
	}
	pngBytes := pngBuf.Bytes()

	tileEnc := media.NewTileDiffEncoder(media.TileDiffConfig{TileSize: 64, MotionThreshold: 0.5})
	if err := tileEnc.SetAnchorPNG(pngBytes); err != nil {
		t.Fatalf("SetAnchorPNG() error = %v", err)
	}
	updatedData := bytes.Clone(pngImg.Pix)
	for y := 8; y < 40; y++ {
		for x := 8; x < 40; x++ {
			off := (y*128 + x) * 4
			updatedData[off], updatedData[off+1], updatedData[off+2], updatedData[off+3] = spot.R, spot.G, spot.B, spot.A
		}
	}
	tileRes, err := tileEnc.Encode(&media.Frame{
		Width: 128, Height: 128, Stride: 128 * 4, Format: media.PixelFormatRGBA, Data: updatedData, Timestamp: 20 * time.Millisecond,
	})
	if err != nil || tileRes.Outcome != media.TileDiffEncoded {
		t.Fatalf("tileEnc.Encode() = (%+v, %v)", tileRes, err)
	}

	gotClientHello := make(chan protocol.ClientHello, 1)
	gotPLI := make(chan protocol.KeyFrameRequest, 4)
	sockPath := filepath.Join(t.TempDir(), "tilediff.sock")
	daemon, err := serve.NewDaemon(serve.DaemonConfig{
		SocketPath: sockPath,
		Codec:      media.CodecH264,
		OnSession: func(sessCtx context.Context, vs *serve.ViewingSession) error {
			gotClientHello <- vs.ClientHello
			if !vs.ServerHello.TileDiff {
				return errors.New("expected ServerHello.TileDiff=true")
			}
			// Send PNG anchor -> valid tile diff -> corrupt tile packet (should trigger PLI, not crash viewer).
			if err := vs.Session.SendVideo(sessCtx, transport.VideoPacket{
				Codec: string(media.CodecPNG), Data: pngBytes, Timestamp: 10 * time.Millisecond, KeyFrame: true,
			}); err != nil {
				return err
			}
			if err := vs.Session.SendVideo(sessCtx, transport.VideoPacket{
				Codec: string(media.CodecTile), Data: tileRes.Packet.Data, Timestamp: 20 * time.Millisecond, KeyFrame: false,
			}); err != nil {
				return err
			}
			if err := vs.Session.SendVideo(sessCtx, transport.VideoPacket{
				Codec: string(media.CodecTile), Data: []byte("corrupt-tile"), Timestamp: 30 * time.Millisecond, KeyFrame: false,
			}); err != nil {
				return err
			}
			for {
				msg, err := vs.Session.RecvControl(sessCtx)
				if err != nil {
					return err
				}
				if msg.Type == protocol.MessageTypeRequestKeyFrame && msg.RequestKeyFrame != nil {
					gotPLI <- *msg.RequestKeyFrame
				}
			}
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

	out := &syncBuffer{}
	runCtx, runCancel := context.WithCancel(ctx)
	client := attach.NewClient(attach.Config{
		SocketPath:   sockPath,
		Codec:        media.CodecH264,
		GraphicsMode: term.GraphicsModeInline,
		Stdout:       out,
		DialLocal: func(dialCtx context.Context) (io.ReadWriteCloser, error) {
			return serve.DialSocket(dialCtx, sockPath)
		},
	})
	t.Cleanup(func() { _ = client.Close() })

	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(runCtx) }()

	select {
	case ch := <-gotClientHello:
		if !ch.IdleLossless || !ch.TileDiff {
			t.Fatalf("ClientHello = {IdleLossless:%v TileDiff:%v}, want both true", ch.IdleLossless, ch.TileDiff)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ClientHello")
	}

	// Wait until the composited tile frame renders with exact spot red at (20,20) and exact bg blue at (100,100).
	deadline := time.Now().Add(5 * time.Second)
	matched := false
	for time.Now().Before(deadline) {
		for _, f := range decodeAllKittyFrames(out.String()) {
			if f.width != 128 || f.height != 128 || len(f.rgba) != 128*128*4 {
				continue
			}
			spotOff := (20*128 + 20) * 4
			bgOff := (100*128 + 100) * 4
			gotSpot := color.RGBA{R: f.rgba[spotOff], G: f.rgba[spotOff+1], B: f.rgba[spotOff+2], A: f.rgba[spotOff+3]}
			gotBG := color.RGBA{R: f.rgba[bgOff], G: f.rgba[bgOff+1], B: f.rgba[bgOff+2], A: f.rgba[bgOff+3]}
			if gotSpot == spot && gotBG == bg {
				matched = true
				break
			}
		}
		if matched {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !matched {
		t.Fatal("timed out waiting for exact composited tile-diff RGBA frame")
	}

	// Corrupt tile packet should trigger PLI instead of fatally terminating the viewer.
	select {
	case <-gotPLI:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for PLI after corrupt CodecTile packet")
	}

	runCancel()
	if err := <-runDone; err != nil {
		t.Fatalf("client.Run() error = %v", err)
	}
}

func TestAttachTileDiffBackwardCompatWithLegacyPeer(t *testing.T) {
	if _, err := media.DiscoverFFmpeg(); err != nil {
		t.Skipf("ffmpeg unavailable: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// Simulate an older v1 peer that ignores TileDiff and replies with TileDiff=false.
	c1, c2 := net.Pipe()
	t.Cleanup(func() { _ = c1.Close(); _ = c2.Close() })

	serverDone := make(chan error, 1)
	go func() {
		res, err := transport.ServerHandshake(ctx, c2, func(ch protocol.ClientHello) protocol.ServerHello {
			return protocol.ServerHello{Version: protocol.Version, Codec: "h264", IdleLossless: false, TileDiff: false}
		})
		if err != nil {
			serverDone <- err
			return
		}
		if !res.Client.TileDiff {
			serverDone <- errors.New("expected client to advertise TileDiff=true")
			return
		}
		sess := transport.NewStreamSession(c2)
		defer sess.Close()
		<-ctx.Done()
		serverDone <- nil
	}()

	client := attach.NewClient(attach.Config{
		Codec: media.CodecH264,
		DialLocal: func(context.Context) (io.ReadWriteCloser, error) {
			return c1, nil
		},
	})
	t.Cleanup(func() { _ = client.Close() })

	hello, err := client.Connect(ctx)
	if err != nil {
		t.Fatalf("client.Connect() against legacy peer error = %v", err)
	}
	if hello.Codec != "h264" || hello.TileDiff {
		t.Fatalf("ServerHello = %+v, want Codec=h264 TileDiff=false", hello)
	}
	cancel()
	if err := <-serverDone; err != nil {
		t.Fatalf("legacy peer error = %v", err)
	}
}
