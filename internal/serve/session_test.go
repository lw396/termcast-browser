package serve

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/transport"
)

func TestDaemonNegotiatesRawAndStreamsWithoutFFmpeg(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome raw-mode daemon test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	pageSrv := startSolidColorPage(t, "#e02020")
	sockPath := filepath.Join(t.TempDir(), "raw.sock")
	startBrowserDaemon(t, ctx, DaemonConfig{
		SocketPath:    sockPath,
		CDPProxyAddr:  "127.0.0.1:0",
		UserDataDir:   filepath.Join(t.TempDir(), "profile"),
		FFmpegBin:     "/nonexistent-ffmpeg-must-not-run",
		InitialURL:    pageSrv.URL,
		InitialWidth:  320,
		InitialHeight: 240,
	})

	conn, err := DialSocket(ctx, sockPath)
	if err != nil {
		t.Fatalf("DialSocket() error = %v", err)
	}
	hello, err := transport.ClientHandshake(ctx, conn, protocol.ClientHello{
		Version:  protocol.Version,
		Viewport: protocol.Viewport{Width: 401, Height: 301},
		Codecs:   []string{"raw", "h264", "vp8"},
	})
	if err != nil {
		_ = conn.Close()
		t.Fatalf("ClientHandshake() error = %v", err)
	}
	if hello.Codec != string(media.CodecRaw) {
		_ = conn.Close()
		t.Fatalf("ServerHello.Codec = %q, want raw", hello.Codec)
	}

	sess := transport.NewStreamSession(conn)
	defer sess.Close()
	assertNonEmptyFocusedPage(t, ctx, sess)

	dec, err := media.NewDecoder(media.DecoderConfig{Codec: media.CodecRaw, FFmpegBin: "/nonexistent-ffmpeg"})
	if err != nil {
		t.Fatalf("NewDecoder(raw) error = %v", err)
	}
	defer dec.Close()

	stream := decodedStream{sess: sess, dec: dec}
	waitForDecodedFrameSize(t, ctx, stream, frameSize{401, 301})

	mustSendControl(t, ctx, sess, protocol.ControlMessage{
		Type:   protocol.MessageTypeResize,
		Resize: &protocol.ResizeEvent{Width: 505, Height: 333},
	})
	waitForDecodedFrameSize(t, ctx, stream, frameSize{505, 333})
}
