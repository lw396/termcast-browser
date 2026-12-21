//go:build linux

package e2e

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/transport"
)

var (
	tileBGSlate = color.RGBA{R: 32, G: 48, B: 64, A: 255}
	tileBGBlue  = color.RGBA{R: 67, G: 99, B: 216, A: 255}
	tileBoxRed  = color.RGBA{R: 230, G: 25, B: 75, A: 255}
	tileBoxGrn  = color.RGBA{R: 60, G: 180, B: 75, A: 255}
	tileBoxOrg  = color.RGBA{R: 245, G: 130, B: 49, A: 255}
)

const tileDiffTestPageHTML = `<!doctype html>
<html>
<head><title>TileDiff Test</title></head>
<body style="margin:0;padding:0;overflow:hidden;position:relative;width:100vw;height:100vh;background:#203040;">
  <div id="bg" style="position:fixed;inset:0;background:#203040;"></div>
  <div id="box" style="position:fixed;left:0;top:0;width:56px;height:56px;background:#e6194b;"></div>
  <canvas id="stripes" width="64" height="64" style="position:fixed;left:400px;top:300px;width:64px;height:64px;image-rendering:pixelated;"></canvas>
  <script>
    const c = document.getElementById('stripes');
    const ctx = c.getContext('2d');
    for (let x = 0; x < 64; x++) {
      ctx.fillStyle = (x % 2 === 0) ? '#000000' : '#ffffff';
      ctx.fillRect(x, 0, 1, 64);
    }
    const bg = document.getElementById('bg');
    const box = document.getElementById('box');
    let bgAlt = false;
    window.addEventListener('keydown', (e) => {
      if (e.key === 'a') {
        box.style.background = '#3cb44b';
      } else if (e.key === 'b') {
        box.style.background = '#f58231';
      } else if (e.key === 'f') {
        bgAlt = !bgAlt;
        bg.style.background = bgAlt ? '#4363d8' : '#203040';
      }
    });
  </script>
</body>
</html>`

func startTileDiffTestSite(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(tileDiffTestPageHTML))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func matchesTileDiffExactSHM(f CapturedKittyFrame, wantBG, wantBox color.RGBA) bool {
	if f.Width != 640 || f.Height != 440 {
		return false
	}
	if f.SamplePixel(image.Pt(28, 28)) != wantBox {
		return false
	}
	if f.SamplePixel(image.Pt(220, 220)) != wantBG {
		return false
	}
	for x := 400; x < 464; x++ {
		want := losslessBlack
		if (x-400)%2 == 1 {
			want = losslessWhite
		}
		if f.SamplePixel(image.Pt(x, 332)) != want {
			return false
		}
	}
	return true
}

func colorNear(got, want color.RGBA, tol int) bool {
	return absInt(int(got.R)-int(want.R)) <= tol &&
		absInt(int(got.G)-int(want.G)) <= tol &&
		absInt(int(got.B)-int(want.B)) <= tol
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func sampleMediaFrame(f *media.Frame, x, y int) color.RGBA {
	off := y*f.Stride + x*4
	return color.RGBA{
		R: f.Data[off],
		G: f.Data[off+1],
		B: f.Data[off+2],
		A: f.Data[off+3],
	}
}

type tileDiffWireSession struct {
	sess  *transport.StreamSession
	hello protocol.ServerHello
}

func dialE2ETileDiffSession(t *testing.T, ctx context.Context, sockPath string, tileDiff bool) tileDiffWireSession {
	t.Helper()
	conn, err := net.DialTimeout("unix", sockPath, 3*time.Second)
	if err != nil {
		t.Fatalf("dial unix socket: %v", err)
	}
	hello, err := transport.ClientHandshake(ctx, conn, protocol.ClientHello{
		Version:      protocol.Version,
		Viewport:     protocol.Viewport{Width: 640, Height: 440, DeviceScaleFactor: 1},
		Codecs:       []string{"h264"},
		IdleLossless: true,
		TileDiff:     tileDiff,
	})
	if err != nil {
		_ = conn.Close()
		t.Fatalf("ClientHandshake(tileDiff=%v) error = %v", tileDiff, err)
	}
	sess := transport.NewStreamSession(conn)
	t.Cleanup(func() { _ = sess.Close() })
	return tileDiffWireSession{sess: sess, hello: hello}
}

func sendE2ECharKey(t *testing.T, ctx context.Context, sess transport.Session, ch string) {
	t.Helper()
	for _, action := range []protocol.KeyAction{protocol.KeyDown, protocol.KeyUp} {
		if err := sess.SendControl(ctx, protocol.ControlMessage{
			Type: protocol.MessageTypeKey,
			Key:  &protocol.KeyEvent{Action: action, Key: ch, Text: ch},
		}); err != nil {
			t.Fatalf("SendControl(key %q %s) error = %v", ch, action, err)
		}
	}
}

type wirePacketExpect struct {
	label string
	dec   media.Decoder
	match func(transport.VideoPacket, *media.Frame) bool
}

func (w tileDiffWireSession) waitForDecodedPacket(t *testing.T, ctx context.Context, want wirePacketExpect) (transport.VideoPacket, *media.Frame) {
	t.Helper()
	deadline := time.Now().Add(12 * time.Second)
	var seen []string
	for time.Now().Before(deadline) {
		readCtx, cancel := context.WithTimeout(ctx, time.Until(deadline))
		pkt, err := w.sess.RecvVideo(readCtx)
		cancel()
		if err != nil {
			t.Fatalf("RecvVideo() waiting for %s failed: %v (seen=%v)", want.label, err, seen)
		}
		seen = append(seen, fmt.Sprintf("%s(key=%v)", pkt.Codec, pkt.KeyFrame))
		frame, err := want.dec.Decode(&media.EncodedPacket{
			Codec:     media.Codec(pkt.Codec),
			Data:      pkt.Data,
			Timestamp: pkt.Timestamp,
			KeyFrame:  pkt.KeyFrame,
		})
		if err != nil {
			continue
		}
		if want.match(pkt, frame) {
			return pkt, frame
		}
	}
	t.Fatalf("timed out waiting for %s (seen=%v)", want.label, seen)
	return transport.VideoPacket{}, nil
}
