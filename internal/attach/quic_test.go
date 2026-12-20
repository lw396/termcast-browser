package attach_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/attach"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/serve"
	"github.com/lw396/termcast-browser/internal/term"
	"github.com/lw396/termcast-browser/internal/transport"
)

func TestAttachRemoteHotUpgradesToQUICClosesSSHAndContinuesStreaming(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess build test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	env := newAttachTestEnv(t, ctx)
	sshExitMarker := filepath.Join(t.TempDir(), "ssh-exited")
	sshShim := writeTrackingSSHHelper(t, sshExitMarker)

	var sessionStarts atomic.Int32
	sendGreenCh := make(chan struct{}, 1)
	gotKeyCh := make(chan protocol.KeyEvent, 4)

	startAttachQUICDaemon(t, ctx, serve.DaemonConfig{
		SocketPath: env.sockPath,
		QUICAddr:   "127.0.0.1:0",
		OnSession: func(sessCtx context.Context, vs *serve.ViewingSession) error {
			sessionStarts.Add(1)
			enc, err := media.NewFFmpegEncoder(media.EncoderConfig{
				Codec: media.Codec(vs.ServerHello.Codec), Width: 64, Height: 48, FPS: 15,
			})
			if err != nil {
				return err
			}
			defer enc.Close()

			if err := sendSolidFramePacket(sessCtx, vs.Session, enc, makeSolidBlueRGBA(64, 48), 16*time.Millisecond); err != nil {
				return err
			}

			go func() {
				for {
					select {
					case <-sessCtx.Done():
						return
					case <-vs.KeyFrameRequests:
						enc.RequestKeyFrame()
						_ = sendSolidFramePacket(sessCtx, vs.Session, enc, makeSolidBlueRGBA(64, 48), 32*time.Millisecond)
					case <-sendGreenCh:
						enc.RequestKeyFrame()
						_ = sendSolidFramePacket(sessCtx, vs.Session, enc, makeSolidGreenRGBA(64, 48), 48*time.Millisecond)
					}
				}
			}()

			for {
				msg, err := vs.Session.RecvControl(sessCtx)
				if err != nil {
					return err
				}
				if msg.Type == protocol.MessageTypeKey && msg.Key != nil {
					gotKeyCh <- *msg.Key
				}
			}
		},
	})

	inR, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
	out := &syncBuffer{}

	runCtx, runCancel := context.WithCancel(ctx)
	client := attach.NewClient(attach.Config{
		Host:            "quic-host",
		SSHBin:          sshShim,
		RemoteBin:       env.binPath,
		SocketPath:      env.sockPath,
		QUICDialTimeout: 300 * time.Millisecond,
		Stdin:           inR,
		Stdout:          out,
		WinSize:         newFakeWinSizeSource(term.WinSize{Cols: 80, Rows: 24, WidthPx: 640, HeightPx: 480}),
	})
	t.Cleanup(func() { _ = client.Close() })

	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(runCtx) }()

	waitForMatchingKittyBlueFrame(t, out)
	waitForFileExists(t, sshExitMarker, 3*time.Second)

	// After SSH has exited, QUIC must still carry new video frames and keyboard input.
	sendGreenCh <- struct{}{}
	waitForMatchingKittyGreenFrame(t, out)

	if _, err := io.WriteString(inW, "\x1b[120u"); err != nil {
		t.Fatalf("write key error = %v", err)
	}
	select {
	case got := <-gotKeyCh:
		if got.Key != "x" {
			t.Fatalf("got key = %+v, want x", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for key over upgraded QUIC session")
	}

	if got := sessionStarts.Load(); got != 1 {
		t.Fatalf("OnSession called %d times, want 1 (no preemption)", got)
	}

	runCancel()
	if err := <-runDone; err != nil {
		t.Fatalf("client.Run() shutdown error = %v", err)
	}
}

func TestAttachSilentSSHFallbackWhenQUICOffOrUnreachable(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess build test in short mode")
	}

	t.Run("ServerQUICOff", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()

		env := newAttachTestEnv(t, ctx)
		sshExitMarker := filepath.Join(t.TempDir(), "ssh-off-exited")
		sshShim := writeTrackingSSHHelper(t, sshExitMarker)

		startAttachQUICDaemon(t, ctx, serve.DaemonConfig{
			SocketPath: env.sockPath,
			QUICAddr:   serve.QUICAddrOff,
			OnSession:  sendSingleBlueThenWait,
		})

		runCtx, runCancel := context.WithCancel(ctx)
		out := &syncBuffer{}
		client := attach.NewClient(attach.Config{
			Host:       "ssh-only-host",
			SSHBin:     sshShim,
			RemoteBin:  env.binPath,
			SocketPath: env.sockPath,
			Stdout:     out,
		})
		t.Cleanup(func() { _ = client.Close() })

		runDone := make(chan error, 1)
		go func() { runDone <- client.Run(runCtx) }()

		waitForMatchingKittyBlueFrame(t, out)
		time.Sleep(200 * time.Millisecond)
		if _, err := os.Stat(sshExitMarker); err == nil {
			t.Fatal("SSH shim exited unexpectedly when server QUIC is off")
		}

		runCancel()
		if err := <-runDone; err != nil {
			t.Fatalf("client.Run() shutdown error = %v", err)
		}
	})

	t.Run("UnreachableUDPFallsBackSilently", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()

		// Use an unreachable TEST-NET-1 UDP address with a short race timeout so dial times out.
		env := newAttachTestEnv(t, ctx)
		sshExitMarker := filepath.Join(t.TempDir(), "ssh-unreachable-exited")
		sshShim := writeTrackingSSHHelper(t, sshExitMarker)

		sockPath := env.sockPath
		startFakeUnreachableQUICDaemon(t, ctx, sockPath)

		runCtx, runCancel := context.WithCancel(ctx)
		out := &syncBuffer{}
		client := attach.NewClient(attach.Config{
			Host:            "blocked-udp-host",
			SSHBin:          sshShim,
			RemoteBin:       env.binPath,
			SocketPath:      sockPath,
			QUICDialTimeout: 120 * time.Millisecond,
			Stdout:          out,
		})
		t.Cleanup(func() { _ = client.Close() })

		runDone := make(chan error, 1)
		go func() { runDone <- client.Run(runCtx) }()

		waitForMatchingKittyBlueFrame(t, out)
		time.Sleep(250 * time.Millisecond)
		if _, err := os.Stat(sshExitMarker); err == nil {
			t.Fatal("SSH shim exited unexpectedly when UDP was unreachable")
		}

		runCancel()
		if err := <-runDone; err != nil {
			t.Fatalf("client.Run() shutdown error = %v", err)
		}
	})
}

func TestAttachLocalModeDoesNotRequestQUIC(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "local-no-quic.sock")
	clientQUICCh := make(chan bool, 1)
	startAttachQUICDaemon(t, ctx, serve.DaemonConfig{
		SocketPath: sockPath,
		QUICAddr:   "127.0.0.1:0",
		OnSession: func(sessCtx context.Context, vs *serve.ViewingSession) error {
			clientQUICCh <- vs.ClientHello.QUIC
			<-sessCtx.Done()
			return nil
		},
	})

	client := attach.NewClient(attach.Config{
		SocketPath: sockPath,
		DialLocal: func(dialCtx context.Context) (io.ReadWriteCloser, error) {
			return serve.DialSocket(dialCtx, sockPath)
		},
	})
	t.Cleanup(func() { _ = client.Close() })

	hello, err := client.Connect(ctx)
	if err != nil {
		t.Fatalf("Connect() error = %v", err)
	}
	if hello.QUIC != nil {
		t.Fatalf("local ServerHello.QUIC = %+v, want nil", hello.QUIC)
	}
	select {
	case gotQUIC := <-clientQUICCh:
		if gotQUIC {
			t.Fatal("local ClientHello.QUIC = true, want false")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ClientHello.QUIC check")
	}
}

func TestAttachViewerSendsPLIOnAwaitingKeyFrameAndRecovers(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping ffmpeg PLI test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "pli.sock")
	pliSeen := make(chan struct{}, 1)

	startAttachQUICDaemon(t, ctx, serve.DaemonConfig{
		SocketPath: sockPath,
		QUICAddr:   serve.QUICAddrOff,
		OnSession: func(sessCtx context.Context, vs *serve.ViewingSession) error {
			enc, err := media.NewFFmpegEncoder(media.EncoderConfig{
				Codec: media.CodecH264, Width: 64, Height: 48, FPS: 30,
			})
			if err != nil {
				return err
			}
			defer enc.Close()

			blue := makeSolidBlueRGBA(64, 48)
			// Encode and discard frame 1 (keyframe), send frame 2 (delta) so decoder awaits keyframe.
			if _, err := enc.Encode(&media.Frame{Width: 64, Height: 48, Stride: 64 * 4, Format: media.PixelFormatRGBA, Data: blue}); err != nil {
				return err
			}
			delta, err := enc.Encode(&media.Frame{Width: 64, Height: 48, Stride: 64 * 4, Format: media.PixelFormatRGBA, Data: blue, Timestamp: 33 * time.Millisecond})
			if err != nil {
				return err
			}
			if err := vs.Session.SendVideo(sessCtx, transport.VideoPacket{
				Codec: string(delta.Codec), Data: delta.Data, Timestamp: delta.Timestamp, KeyFrame: delta.KeyFrame,
			}); err != nil {
				return err
			}

			for {
				msg, err := vs.Session.RecvControl(sessCtx)
				if err != nil {
					return err
				}
				if msg.Type == protocol.MessageTypeRequestKeyFrame {
					select {
					case pliSeen <- struct{}{}:
					default:
					}
					enc.RequestKeyFrame()
					if err := sendSolidFramePacket(sessCtx, vs.Session, enc, blue, 66*time.Millisecond); err != nil {
						return err
					}
				}
			}
		},
	})

	runCtx, runCancel := context.WithCancel(ctx)
	out := &syncBuffer{}
	client := attach.NewClient(attach.Config{
		SocketPath: sockPath,
		Codec:      media.CodecH264,
		Stdout:     out,
		DialLocal: func(dialCtx context.Context) (io.ReadWriteCloser, error) {
			return serve.DialSocket(dialCtx, sockPath)
		},
	})
	t.Cleanup(func() { _ = client.Close() })

	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(runCtx) }()

	select {
	case <-pliSeen:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Viewer to send request_keyframe (PLI)")
	}
	waitForMatchingKittyBlueFrame(t, out)

	runCancel()
	if err := <-runDone; err != nil {
		t.Fatalf("client.Run() shutdown error = %v", err)
	}
}

func TestAttachQUICUpgradesViaClientResolvedSSHHostIP(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess build test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	env := newAttachTestEnv(t, ctx)
	sshExitMarker := filepath.Join(t.TempDir(), "ssh-resolved-exited")
	sshShim := writeTrackingSSHHelper(t, sshExitMarker)

	// Start daemon bound to wildcard :0 (so server Addrs contains only non-loopback IPs or none),
	// and connect with Host "alice@127.0.0.1" so client resolves 127.0.0.1:<port> and upgrades!
	startAttachQUICDaemon(t, ctx, serve.DaemonConfig{
		SocketPath: env.sockPath,
		QUICAddr:   ":0",
		OnSession:  sendSingleBlueThenWait,
	})

	runCtx, runCancel := context.WithCancel(ctx)
	out := &syncBuffer{}
	client := attach.NewClient(attach.Config{
		Host:            "alice@127.0.0.1",
		SSHBin:          sshShim,
		RemoteBin:       env.binPath,
		SocketPath:      env.sockPath,
		QUICDialTimeout: 300 * time.Millisecond,
		Stdout:          out,
	})
	t.Cleanup(func() { _ = client.Close() })

	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(runCtx) }()

	waitForMatchingKittyBlueFrame(t, out)
	waitForFileExists(t, sshExitMarker, 3*time.Second)

	runCancel()
	if err := <-runDone; err != nil {
		t.Fatalf("client.Run() shutdown error = %v", err)
	}
}

func startAttachQUICDaemon(t *testing.T, ctx context.Context, cfg serve.DaemonConfig) *serve.Daemon {
	t.Helper()
	daemon, err := serve.NewDaemon(cfg)
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}
	dCtx, dCancel := context.WithCancel(ctx)
	dDone := make(chan error, 1)
	go func() { dDone <- daemon.Run(dCtx) }()
	t.Cleanup(func() {
		dCancel()
		<-dDone
	})
	<-daemon.Ready()
	return daemon
}

func startFakeUnreachableQUICDaemon(t *testing.T, ctx context.Context, sockPath string) {
	t.Helper()
	// Open a silent UDP socket that receives packets and drops them (simulating a UDP firewall blackhole).
	blackhole, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket(blackhole) error = %v", err)
	}
	t.Cleanup(func() { _ = blackhole.Close() })

	ipc := serve.NewIPCServer(sockPath)
	dCtx, dCancel := context.WithCancel(ctx)
	dDone := make(chan error, 1)
	go func() {
		dDone <- ipc.Serve(dCtx, func(connCtx context.Context, conn net.Conn) {
			res, err := transport.ServerHandshake(connCtx, conn, func(ch protocol.ClientHello) protocol.ServerHello {
				return protocol.ServerHello{
					Version: protocol.Version,
					Codec:   string(media.CodecH264),
					QUIC: &protocol.QUICBootstrap{
						Addrs:      []string{blackhole.LocalAddr().String()},
						SPKISHA256: strings.Repeat("a", 64),
						Token:      "blackhole-token",
					},
				}
			})
			if err != nil {
				return
			}
			sess := transport.NewStreamSession(conn)
			defer sess.Close()
			_ = sendSingleBlueThenWait(connCtx, &serve.ViewingSession{
				ClientHello: res.Client,
				ServerHello: res.Server,
				Session:     sess,
			})
		})
	}()
	t.Cleanup(func() {
		dCancel()
		<-dDone
	})
	<-ipc.Ready()
}

func writeTrackingSSHHelper(t *testing.T, exitMarker string) string {
	t.Helper()
	scriptPath := filepath.Join(t.TempDir(), "ssh-track-helper.sh")
	script := fmt.Sprintf(`#!/bin/sh
while [ "$#" -gt 0 ]; do
  if [ "$1" = "--" ]; then
    shift
    break
  fi
  shift
done
shift
/bin/sh -c "exec $*"
status=$?
echo "$status" > %q
exit "$status"
`, exitMarker)
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write tracking ssh helper: %v", err)
	}
	return scriptPath
}

func waitForFileExists(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s to exist", path)
}

func sendSolidFramePacket(ctx context.Context, sess transport.Session, enc media.Encoder, rgba []byte, ts time.Duration) error {
	pkt, err := enc.Encode(&media.Frame{
		Width: 64, Height: 48, Stride: 64 * 4, Format: media.PixelFormatRGBA, Data: rgba, Timestamp: ts,
	})
	if err != nil {
		return err
	}
	return sess.SendVideo(ctx, transport.VideoPacket{
		Codec: string(pkt.Codec), Data: pkt.Data, Timestamp: pkt.Timestamp, KeyFrame: pkt.KeyFrame,
	})
}

func sendSingleBlueThenWait(ctx context.Context, vs *serve.ViewingSession) error {
	enc, err := media.NewFFmpegEncoder(media.EncoderConfig{
		Codec: media.Codec(vs.ServerHello.Codec), Width: 64, Height: 48, FPS: 15,
	})
	if err != nil {
		return err
	}
	defer enc.Close()

	if err := sendSolidFramePacket(ctx, vs.Session, enc, makeSolidBlueRGBA(64, 48), 16*time.Millisecond); err != nil {
		return err
	}
	<-ctx.Done()
	return nil
}

func makeSolidGreenRGBA(w, h int) []byte {
	buf := make([]byte, w*h*4)
	for i := 0; i < len(buf); i += 4 {
		buf[i] = 20
		buf[i+1] = 220
		buf[i+2] = 40
		buf[i+3] = 255
	}
	return buf
}

func waitForMatchingKittyGreenFrame(t *testing.T, out *syncBuffer) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, f := range decodeAllKittyFrames(out.String()) {
			if len(f.rgba) < 4 {
				continue
			}
			mid := ((f.height/2)*f.width + (f.width / 2)) * 4
			if mid+3 < len(f.rgba) && f.rgba[mid] < 80 && f.rgba[mid+1] > 150 && f.rgba[mid+2] < 100 {
				return
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("timed out waiting for green Kitty frame after QUIC upgrade")
}
