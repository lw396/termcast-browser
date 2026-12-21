package serve

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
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

func TestDaemonRejectsInvalidHWAccelMode(t *testing.T) {
	_, err := NewDaemon(DaemonConfig{
		SocketPath: filepath.Join(t.TempDir(), "bad.sock"),
		HWAccel:    media.HWAccelMode("invalid"),
	})
	if err == nil {
		t.Fatal("NewDaemon(invalid hwaccel) error = nil, want error")
	}
}

func TestPumpCapturedFramesDynamicBitrateStepDownRecoveryAndPLI(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	var fakeClockMu sync.Mutex
	fakeNow := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	advanceClock := func(d time.Duration) {
		fakeClockMu.Lock()
		fakeNow = fakeNow.Add(d)
		fakeClockMu.Unlock()
	}
	readClock := func() time.Time {
		fakeClockMu.Lock()
		defer fakeClockMu.Unlock()
		return fakeNow
	}

	enc := &recordingAdaptiveEncoder{bitrateKbps: media.ViewportBaseBitrateKbps(1280, 720)}
	sess := &recordingAdaptiveSession{queueCap: 4}
	frames := make(chan chrome.CapturedFrame, 32)
	pliCh := make(chan struct{}, 1)
	done := make(chan error, 1)

	ctrl := media.NewBitrateController(media.BitrateConfig{
		MinKbps:           400,
		MaxKbps:           6000,
		CongestionSamples: 2,
		RecoverySamples:   2,
		StepDownCooldown:  time.Second,
		StepUpCooldown:    time.Second,
		Now:               readClock,
	}, 1280, 720)

	go func() {
		done <- pumpCapturedFrames(ctx, framePump{
			sess:        sess,
			frames:      frames,
			enc:         enc,
			pliRequests: pliCh,
			bitrateCtrl: ctrl,
		})
	}()

	rgba := make([]byte, 1280*720*4)
	sendFrame := func(congested bool) {
		if congested {
			sess.setCongested(3, true)
		} else {
			sess.setCongested(0, false)
		}
		advanceClock(1500 * time.Millisecond)
		frames <- chrome.CapturedFrame{Width: 1280, Height: 720, Data: rgba}
	}

	// Sustained congestion steps bitrate down twice.
	for range 4 {
		sendFrame(true)
	}
	waitUntil(t, 2*time.Second, func() bool { return sess.sentCount() >= 4 })

	// Recovery steps bitrate back up.
	for range 4 {
		sendFrame(false)
	}
	waitUntil(t, 2*time.Second, func() bool { return sess.sentCount() >= 8 })

	// Trigger PLI and confirm an immediate forced keyframe packet is sent.
	beforeCount := sess.sentCount()
	pliCh <- struct{}{}
	waitUntil(t, 2*time.Second, func() bool { return sess.sentCount() > beforeCount })

	close(frames)
	if err := <-done; err != nil {
		t.Fatalf("pumpCapturedFrames() error = %v", err)
	}

	history := enc.bitrateHistory()
	if len(history) < 2 {
		t.Fatalf("expected bitrate step-down and recovery adjustments, got history = %v", history)
	}
	if history[0] >= 2500 {
		t.Fatalf("first bitrate adjustment = %d, want < 2500 step-down (history=%v)", history[0], history)
	}
	last := history[len(history)-1]
	minSeen := history[0]
	for _, b := range history {
		minSeen = min(minSeen, b)
	}
	if last <= minSeen {
		t.Fatalf("expected bitrate recovery above min %d, got history = %v", minSeen, history)
	}
	if enc.keyFrameReqs.Load() == 0 {
		t.Fatal("expected PLI to call RequestKeyFrame()")
	}
	if !sess.lastPacket().KeyFrame {
		t.Fatal("expected last sent video packet after PLI to be a keyframe")
	}
}

func TestDaemonRemoteH264HWProbeFallbackAndPLIRecovery(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome + ffmpeg H.264 fallback/PLI test in short mode")
	}
	realFFmpeg, err := media.DiscoverFFmpeg()
	if err != nil {
		t.Skipf("real ffmpeg unavailable: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	logFile := filepath.Join(t.TempDir(), "ffmpeg-serve.log")
	fakeFFmpeg := filepath.Join(t.TempDir(), "fake-ffmpeg")
	script := fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
case " $* " in
  *" -c:v h264_nvenc "*|*" -c:v h264_vaapi "*|*" -c:v h264_videotoolbox "*)
    echo "hw unavailable" >&2
    exit 1
    ;;
esac
exec %q "$@"
`, logFile, realFFmpeg)
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile(fake-ffmpeg) error = %v", err)
	}

	pageSrv := startSolidColorPage(t, "#20a040")
	sockPath := filepath.Join(t.TempDir(), "h264-pli.sock")
	startBrowserDaemon(t, ctx, DaemonConfig{
		SocketPath:    sockPath,
		CDPProxyAddr:  "127.0.0.1:0",
		QUICAddr:      "off",
		UserDataDir:   filepath.Join(t.TempDir(), "profile"),
		FFmpegBin:     fakeFFmpeg,
		HWAccel:       media.HWAccelAuto,
		InitialURL:    pageSrv.URL,
		InitialWidth:  320,
		InitialHeight: 240,
		Codec:         media.CodecH264,
	})

	conn, err := DialSocket(ctx, sockPath)
	if err != nil {
		t.Fatalf("DialSocket() error = %v", err)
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

	sess := transport.NewStreamSession(conn)
	defer sess.Close()
	assertNonEmptyFocusedPage(t, ctx, sess)

	dec1, err := media.NewFFmpegDecoder(media.DecoderConfig{Codec: media.CodecH264, FFmpegBin: realFFmpeg})
	if err != nil {
		t.Fatalf("NewFFmpegDecoder(1) error = %v", err)
	}
	defer dec1.Close()

	// Verify initial frame streams cleanly after hardware probe fallback.
	waitForDecodedFrameSize(t, ctx, decodedStream{sess: sess, dec: dec1}, frameSize{320, 240})

	// Wait past the recent-keyframe in-flight PLI suppression window before requesting mid-stream recovery.
	time.Sleep(200 * time.Millisecond)

	// Spin up a fresh decoder mid-stream and send request_keyframe (PLI) to recover immediately.
	dec2, err := media.NewFFmpegDecoder(media.DecoderConfig{Codec: media.CodecH264, FFmpegBin: realFFmpeg})
	if err != nil {
		t.Fatalf("NewFFmpegDecoder(2) error = %v", err)
	}
	defer dec2.Close()

	mustSendControl(t, ctx, sess, protocol.ControlMessage{Type: protocol.MessageTypeRequestKeyFrame})
	waitForDecodedFrameSize(t, ctx, decodedStream{sess: sess, dec: dec2}, frameSize{320, 240})

	logged, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("ReadFile(log) error = %v", err)
	}
	if !strings.Contains(string(logged), "-c:v h264_") || !strings.Contains(string(logged), "-c:v libx264") {
		t.Fatalf("expected hardware probe and libx264 fallback in log:\n%s", string(logged))
	}
}

type recordingAdaptiveEncoder struct {
	mu           sync.Mutex
	bitrateKbps  int
	history      []int
	forceNextKey bool
	keyFrameReqs atomic.Int32
}

func (e *recordingAdaptiveEncoder) Encode(frame *media.Frame) (*media.EncodedPacket, error) {
	e.mu.Lock()
	kf := e.forceNextKey
	e.forceNextKey = false
	e.mu.Unlock()
	return &media.EncodedPacket{
		Codec:     media.CodecH264,
		Data:      []byte{1, 2, 3, 4},
		Timestamp: frame.Timestamp,
		KeyFrame:  kf,
	}, nil
}

func (e *recordingAdaptiveEncoder) Close() error { return nil }

func (e *recordingAdaptiveEncoder) RequestKeyFrame() {
	e.keyFrameReqs.Add(1)
	e.mu.Lock()
	e.forceNextKey = true
	e.mu.Unlock()
}

func (e *recordingAdaptiveEncoder) SetBitrate(kbps int) {
	e.mu.Lock()
	e.bitrateKbps = kbps
	e.history = append(e.history, kbps)
	e.mu.Unlock()
}

func (e *recordingAdaptiveEncoder) bitrateHistory() []int {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]int, len(e.history))
	copy(out, e.history)
	return out
}

type recordingAdaptiveSession struct {
	mu       sync.Mutex
	queueCap int
	queued   int
	dropped  uint64
	sent     []transport.VideoPacket
}

func (s *recordingAdaptiveSession) setCongested(queued int, bumpDrop bool) {
	s.mu.Lock()
	s.queued = queued
	if bumpDrop {
		s.dropped++
	}
	s.mu.Unlock()
}

func (s *recordingAdaptiveSession) VideoSendStats() transport.VideoSendStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return transport.VideoSendStats{
		QueuedFrames:  s.queued,
		QueueCapacity: s.queueCap,
		DroppedFrames: s.dropped,
	}
}

func (s *recordingAdaptiveSession) SendVideo(_ context.Context, pkt transport.VideoPacket) error {
	s.mu.Lock()
	s.sent = append(s.sent, pkt)
	s.mu.Unlock()
	return nil
}

func (s *recordingAdaptiveSession) RecvVideo(ctx context.Context) (transport.VideoPacket, error) {
	<-ctx.Done()
	return transport.VideoPacket{}, ctx.Err()
}

func (s *recordingAdaptiveSession) SendControl(_ context.Context, _ protocol.ControlMessage) error {
	return nil
}

func (s *recordingAdaptiveSession) RecvControl(ctx context.Context) (protocol.ControlMessage, error) {
	<-ctx.Done()
	return protocol.ControlMessage{}, ctx.Err()
}

func (s *recordingAdaptiveSession) Close() error { return nil }

func (s *recordingAdaptiveSession) sentCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sent)
}

func (s *recordingAdaptiveSession) lastPacket() transport.VideoPacket {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.sent) == 0 {
		return transport.VideoPacket{}
	}
	return s.sent[len(s.sent)-1]
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("condition not satisfied within %s", timeout)
}
