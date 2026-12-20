package serve

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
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

func TestDaemonHandlesPasteControlAndPushesClipboardEvents(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome clipboard daemon test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	var mu sync.Mutex
	var taValue string
	var focused bool
	pageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/report" {
			_ = r.ParseForm()
			mu.Lock()
			taValue = r.FormValue("text")
			focused = r.FormValue("focused") == "1"
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><body style="margin:0;">
<textarea id="ta" style="position:fixed;left:0;top:0;width:300px;height:100px;"></textarea>
<button id="copy-btn" style="position:fixed;left:0;top:120px;width:200px;height:60px;">Copy</button>
<script>
const ta = document.getElementById('ta');
function report(foc) {
  fetch('/report', {
    method: 'POST',
    headers: {'Content-Type': 'application/x-www-form-urlencoded'},
    body: new URLSearchParams({ text: ta.value, focused: foc ? '1' : '0' }),
  });
}
ta.addEventListener('focus', () => report(true));
ta.addEventListener('input', () => report(true));
document.getElementById('copy-btn').addEventListener('click', () => {
  navigator.clipboard.writeText('daemon copy 中文\nline2').catch(() => {});
});
</script></body></html>`))
	}))
	t.Cleanup(pageSrv.Close)

	sockPath := filepath.Join(t.TempDir(), "clipboard.sock")
	startBrowserDaemon(t, ctx, DaemonConfig{
		SocketPath:    sockPath,
		CDPProxyAddr:  "127.0.0.1:0",
		UserDataDir:   filepath.Join(t.TempDir(), "profile"),
		InitialURL:    pageSrv.URL,
		InitialWidth:  400,
		InitialHeight: 300,
	})

	conn, err := DialSocket(ctx, sockPath)
	if err != nil {
		t.Fatalf("DialSocket() error = %v", err)
	}
	if _, err := transport.ClientHandshake(ctx, conn, protocol.ClientHello{
		Version:  protocol.Version,
		Viewport: protocol.Viewport{Width: 400, Height: 300},
		Codecs:   []string{"raw"},
	}); err != nil {
		_ = conn.Close()
		t.Fatalf("ClientHandshake() error = %v", err)
	}
	sess := transport.NewStreamSession(conn)
	defer sess.Close()
	assertNonEmptyFocusedPage(t, ctx, sess)

	clickAt := func(x, y float64) {
		for _, act := range []protocol.MouseAction{protocol.MouseDown, protocol.MouseUp} {
			mustSendControl(t, ctx, sess, protocol.ControlMessage{
				Type:  protocol.MessageTypeMouse,
				Mouse: &protocol.MouseEvent{Action: act, Button: protocol.MouseButtonLeft, X: x, Y: y},
			})
		}
	}

	clickAt(60, 40)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		ok := focused
		mu.Unlock()
		if ok {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	wantPaste := "hello\n世界 <>&\"'"
	mustSendControl(t, ctx, sess, protocol.ControlMessage{
		Type:  protocol.MessageTypePaste,
		Paste: &protocol.PasteEvent{Text: wantPaste},
	})
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		got := taValue
		mu.Unlock()
		if got == wantPaste {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	mu.Lock()
	gotPaste := taValue
	mu.Unlock()
	if gotPaste != wantPaste {
		t.Fatalf("textarea after paste = %q, want %q", gotPaste, wantPaste)
	}

	clickAt(60, 150)
	waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
	defer waitCancel()
	for {
		msg, err := sess.RecvControl(waitCtx)
		if err != nil {
			t.Fatalf("RecvControl(clipboard) error = %v", err)
		}
		if msg.Type == protocol.MessageTypeClipboard && msg.Clipboard != nil {
			if msg.Clipboard.Text != "daemon copy 中文\nline2" {
				t.Fatalf("clipboard text = %q, want %q", msg.Clipboard.Text, "daemon copy 中文\nline2")
			}
			return
		}
	}
}
