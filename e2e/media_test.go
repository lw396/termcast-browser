//go:build linux

package e2e

import (
	"context"
	"errors"
	"net"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/lw396/termcast-browser/internal/config"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/transport"
)

func TestE2EMediaHWAccelAutoFallbackAndOffOverPTY(t *testing.T) {
	realFFmpeg, err := media.DiscoverFFmpeg()
	if err != nil {
		t.Skipf("real ffmpeg unavailable: %v", err)
	}

	t.Run("AutoFallsBackSilentlyOverPTY", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
		defer cancel()

		page := startSplitRedBluePage(t)
		h := NewHarness(t, testBinaryPath)
		shim := writeHWFallbackFFmpegShim(t, realFFmpeg)
		serveEnv := envWithPrependedPath(h.Env(), shim.BinDir)

		h.startServeWithEnv(t, ctx, serveWithEnvOptions{
			env:  serveEnv,
			args: []string{"--hwaccel", "auto", "--quic-addr", "off", "--codec", "h264", "--initial-url", page.URL},
		})

		cfgPath := filepath.Join(h.TempDir, "hwaccel-fallback-config.json")
		prefs := config.Defaults()
		prefs.Quality = config.QualityBalanced
		if err := config.Save(cfgPath, prefs); err != nil {
			t.Fatalf("config.Save(balanced) error = %v", err)
		}

		viewer, err := h.StartAttach(
			ctx,
			pty.Winsize{Cols: 80, Rows: 24, X: 640, Y: 480},
			"--config", cfgPath,
			"--codec", "h264",
		)
		if err != nil {
			t.Fatalf("StartAttach() error = %v", err)
		}
		defer viewer.Close()

		waitForRawMode(t, viewer)
		vt := NewVirtualKittyTerminal(viewer, VirtualKittyConfig{SupportSHM: false, SupportFile: false})
		frame := waitForMatchedKittyModeFrame(t, vt, "d")
		if frame.Width == 0 || frame.Height == 0 {
			t.Fatalf("unexpected empty rendered frame: %+v", frame)
		}

		logged := shim.ReadLog(t)
		if !strings.Contains(logged, "-c:v h264_") {
			t.Fatalf("expected hardware encoder probe attempt in log, got:\n%s", logged)
		}
		if !strings.Contains(logged, "-c:v libx264") {
			t.Fatalf("expected libx264 fallback in log, got:\n%s", logged)
		}
	})

	t.Run("OffSkipsHardwareProbe", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()

		page := startSplitRedBluePage(t)
		h := NewHarness(t, testBinaryPath)
		shim := writeHWFallbackFFmpegShim(t, realFFmpeg)
		serveEnv := envWithPrependedPath(h.Env(), shim.BinDir)

		h.startServeWithEnv(t, ctx, serveWithEnvOptions{
			env:  serveEnv,
			args: []string{"--hwaccel", "off", "--quic-addr", "off", "--codec", "h264", "--initial-url", page.URL},
		})

		sess := dialE2EH264Session(t, ctx, h.SocketPath)
		defer sess.Close()

		dec, err := media.NewFFmpegDecoder(media.DecoderConfig{Codec: media.CodecH264, FFmpegBin: realFFmpeg})
		if err != nil {
			t.Fatalf("NewFFmpegDecoder() error = %v", err)
		}
		defer dec.Close()

		waitForDecodedH264Frame(t, ctx, sess, dec)

		logged := shim.ReadLog(t)
		if strings.Contains(logged, "-c:v h264_") {
			t.Fatalf("--hwaccel=off must not probe hardware encoders, got log:\n%s", logged)
		}
		if !strings.Contains(logged, "-c:v libx264") {
			t.Fatalf("expected libx264 invocation in log, got:\n%s", logged)
		}
	})
}

func TestE2EMediaRealFFmpegPLIKeyFrameRecovery(t *testing.T) {
	realFFmpeg, err := media.DiscoverFFmpeg()
	if err != nil {
		t.Skipf("real ffmpeg unavailable: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	page := startSplitRedBluePage(t)
	h := NewHarness(t, testBinaryPath)
	h.StartServeReady(t, ctx, "--quic-addr", "off", "--codec", "h264", "--initial-url", page.URL)

	sess := dialE2EH264Session(t, ctx, h.SocketPath)
	defer sess.Close()

	dec1, err := media.NewFFmpegDecoder(media.DecoderConfig{Codec: media.CodecH264, FFmpegBin: realFFmpeg})
	if err != nil {
		t.Fatalf("NewFFmpegDecoder(1) error = %v", err)
	}
	defer dec1.Close()

	// Consume initial frame so stream is active, then wait past the recent-keyframe suppression window.
	waitForDecodedH264Frame(t, ctx, sess, dec1)
	time.Sleep(200 * time.Millisecond)

	// Start a fresh decoder mid-stream and request a keyframe via PLI.
	dec2, err := media.NewFFmpegDecoder(media.DecoderConfig{Codec: media.CodecH264, FFmpegBin: realFFmpeg})
	if err != nil {
		t.Fatalf("NewFFmpegDecoder(2) error = %v", err)
	}
	defer dec2.Close()

	if err := sess.SendControl(ctx, protocol.ControlMessage{Type: protocol.MessageTypeRequestKeyFrame}); err != nil {
		t.Fatalf("SendControl(request_keyframe) error = %v", err)
	}

	frame := waitForDecodedH264Frame(t, ctx, sess, dec2)
	if frame.Width != 320 || frame.Height != 240 {
		t.Fatalf("decoded PLI frame size = %dx%d, want 320x240", frame.Width, frame.Height)
	}
}

func TestE2EDoctorReportsHardwareEncoderProbe(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	h := NewHarness(t, testBinaryPath)
	cmd := exec.CommandContext(ctx, h.BinaryPath, "doctor")
	cmd.Env = h.Env()
	res, err := runCommand(cmd)
	if err != nil {
		t.Fatalf("doctor error = %v\nstdout:\n%s\nstderr:\n%s", err, res.Stdout, res.Stderr)
	}
	if !strings.Contains(res.Stdout, "Hardware Encoder:") {
		t.Fatalf("doctor output missing Hardware Encoder section:\n%s", res.Stdout)
	}
}

func dialE2EH264Session(t *testing.T, ctx context.Context, sockPath string) *transport.StreamSession {
	t.Helper()
	conn, err := net.DialTimeout("unix", sockPath, 3*time.Second)
	if err != nil {
		t.Fatalf("dial unix socket: %v", err)
	}
	hello, err := transport.ClientHandshake(ctx, conn, protocol.ClientHello{
		Version:  protocol.Version,
		Viewport: protocol.Viewport{Width: 320, Height: 240},
		Codecs:   []string{"h264"},
	})
	if err != nil {
		_ = conn.Close()
		t.Fatalf("ClientHandshake() error = %v", err)
	}
	if hello.Codec != string(media.CodecH264) {
		_ = conn.Close()
		t.Fatalf("ServerHello.Codec = %q, want h264", hello.Codec)
	}
	return transport.NewStreamSession(conn)
}

func waitForDecodedH264Frame(t *testing.T, ctx context.Context, sess *transport.StreamSession, dec *media.FFmpegDecoder) *media.Frame {
	t.Helper()
	readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	for {
		pkt, err := sess.RecvVideo(readCtx)
		if err != nil {
			t.Fatalf("RecvVideo() error = %v", err)
		}
		frame, err := dec.Decode(&media.EncodedPacket{
			Codec:     media.Codec(pkt.Codec),
			Data:      pkt.Data,
			Timestamp: pkt.Timestamp,
			KeyFrame:  pkt.KeyFrame,
		})
		if errors.Is(err, media.ErrAwaitingKeyFrame) {
			continue
		}
		if err != nil {
			t.Fatalf("Decode() error = %v", err)
		}
		return frame
	}
}
