package attach_test

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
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

func TestAttachInteractiveInputDynamicResizeAndCtrlBackslashExit(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome + ffmpeg interactive attach test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	page := newAttachInteractivePage(t)
	env := newAttachTestEnv(t, ctx)
	startBrowserDaemonForAttach(t, ctx, env.sockPath, page.url)

	rc := startRunningAttachClient(t, ctx, env, term.WinSize{Cols: 80, Rows: 24, WidthPx: 480, HeightPx: 320})
	page.waitFor(t, 10*time.Second, func(s attachPageState) bool { return s.width == 480 && s.height == 294 })
	waitForKittyFrameSize(t, rc.out, image.Pt(480, 294))

	if _, err := io.WriteString(rc.inW, "\x1b[<0;10;4M\x1b[<0;10;4m\x1b[104u\x1b[105u\x1b[99;5u\x1b[27u"); err != nil {
		t.Fatalf("write input error = %v", err)
	}
	page.waitFor(t, 5*time.Second, func(s attachPageState) bool {
		return s.clicks >= 1 && s.text == "hi" && s.ctrlC && s.escaped
	})

	rc.winSrc.push(term.WinSize{Cols: 60, Rows: 20, WidthPx: 600, HeightPx: 400})
	page.waitFor(t, 5*time.Second, func(s attachPageState) bool { return s.width == 600 && s.height == 360 })
	waitForKittyFrameSize(t, rc.out, image.Pt(600, 360))

	if _, err := io.WriteString(rc.inW, "\x1b[92;5u"); err != nil {
		t.Fatalf("write Ctrl+\\ error = %v", err)
	}
	waitForRunExit(t, rc.runDone, "Ctrl+\\")

	rendered := rc.out.String()
	for _, want := range []string{"\x1b[?1049h", "\x1b[>31u", "\x1b[?1006h", "\x1b[?1049l", "\x1b[<u", "\x1b[?1006l"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("terminal output missing %q", want)
		}
	}
	if page.snapshot().ctrlBackslash {
		t.Fatal("Ctrl+\\ leaked to remote page")
	}
}

func waitForKittyFrameSize(t *testing.T, out *syncBuffer, want image.Point) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, f := range decodeAllKittyFrames(out.String()) {
			if f.width == want.X && f.height == want.Y {
				return
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for Kitty frame %dx%d", want.X, want.Y)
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

const attachInteractiveHTML = `<!doctype html>
<html>
<body style="margin:0;background:#1080c0;">
<button id="btn" style="position:fixed;left:0;top:0;width:240px;height:140px;">Click</button>
<input id="box" style="position:fixed;left:0;top:160px;width:240px;height:40px;" />
<script>
let clicks = 0, ctrlc = 0, esc = 0, ctrlbs = 0;
const box = document.getElementById('box');
function report() {
  const p = new URLSearchParams({
    clicks: String(clicks), text: box.value, ctrlc: String(ctrlc),
    esc: String(esc), ctrlbs: String(ctrlbs),
    w: String(window.innerWidth), h: String(window.innerHeight),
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
</html>`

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
		_, _ = w.Write([]byte(attachInteractiveHTML))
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

type fakeAgentChans struct {
	mouse    chan protocol.MouseEvent
	takeover chan protocol.TakeoverEvent
}

func TestAttachAgentSpaceAspectFitLetterboxClickAndTakeoverPause(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess build test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	chans := fakeAgentChans{
		mouse:    make(chan protocol.MouseEvent, 4),
		takeover: make(chan protocol.TakeoverEvent, 4),
	}
	env := newAttachTestEnv(t, ctx)
	startFakeAgentSpaceDaemon(t, ctx, env.sockPath, chans)

	runCtx, runCancel := context.WithCancel(ctx)
	rc := startRunningAttachClient(t, runCtx, env, term.WinSize{Cols: 60, Rows: 20, WidthPx: 600, HeightPx: 400})

	waitForOutputContains(t, rc.out, "agent ·", "● LIVE")
	waitForLetterboxedBlueFrame(t, rc.out, image.Pt(600, 360))
	assertAgentLetterboxAndPillarboxClicks(t, rc, chans.mouse)
	assertAgentTakeoverToggleAndResume(t, rc, chans.takeover)

	runCancel()
	if err := <-rc.runDone; err != nil {
		t.Fatalf("client.Run() shutdown error = %v", err)
	}
}

func startFakeAgentSpaceDaemon(t *testing.T, ctx context.Context, sockPath string, chans fakeAgentChans) {
	t.Helper()
	daemon, err := serve.NewDaemon(serve.DaemonConfig{
		SocketPath: sockPath,
		OnSession: func(sessCtx context.Context, vs *serve.ViewingSession) error {
			return runFakeAgentSpaceSession(sessCtx, vs, chans)
		},
	})
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}
	runCtx, runCancel := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- daemon.Run(runCtx) }()
	t.Cleanup(func() { runCancel(); <-runDone })
	<-daemon.Ready()
}

func assertAgentLetterboxAndPillarboxClicks(t *testing.T, rc runningAttachClient, gotMouse <-chan protocol.MouseEvent) {
	t.Helper()
	_, _ = io.WriteString(rc.inW, "\x1b[<0;30;3M\x1b[<0;47;6M\x1b[<0;47;6m")
	assertNextMouseDownNear(t, gotMouse, image.Pt(930, 80))
	select {
	case up := <-gotMouse:
		if up.Action != protocol.MouseUp {
			t.Fatalf("expected MouseUp after MouseDown, got %+v", up)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Agent Space MouseUp")
	}

	rc.winSrc.push(term.WinSize{Cols: 100, Rows: 17, WidthPx: 1000, HeightPx: 340})
	waitForPillarboxedBlueFrame(t, rc.out, image.Pt(1000, 300))

	_, _ = io.WriteString(rc.inW, "\x1b[<0;5;10M\x1b[<0;51;10M\x1b[<0;51;10m")
	assertNextMouseDownNear(t, gotMouse, image.Pt(610, 300))
}

func assertNextMouseDownNear(t *testing.T, gotMouse <-chan protocol.MouseEvent, want image.Point) {
	t.Helper()
	select {
	case m := <-gotMouse:
		if m.Action != protocol.MouseDown ||
			m.X < float64(want.X-1) || m.X > float64(want.X+1) ||
			m.Y < float64(want.Y-1) || m.Y > float64(want.Y+1) {
			t.Fatalf("forwarded MouseDown = (%.2f, %.2f) action=%s, want near (%d, %d)", m.X, m.Y, m.Action, want.X, want.Y)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for mapped Agent Space mouse click near %v", want)
	}
}

func assertAgentTakeoverToggleAndResume(t *testing.T, rc runningAttachClient, gotTakeover <-chan protocol.TakeoverEvent) {
	t.Helper()
	beforeResize := rc.out.Len()
	rc.winSrc.push(term.WinSize{Cols: 60, Rows: 20, WidthPx: 600, HeightPx: 400})
	waitForOutputAfter(t, outputExpect{out: rc.out, offset: beforeResize, wants: []string{"● LIVE"}})

	beforePause := rc.out.Len()
	_, _ = io.WriteString(rc.inW, "\x1b[112;6u")
	assertNextTakeover(t, gotTakeover, true)
	waitForOutputAfter(t, outputExpect{out: rc.out, offset: beforePause, wants: []string{"‖ PAUSED"}})

	beforeResume := rc.out.Len()
	_, _ = io.WriteString(rc.inW, "\x1b[<0;55;2M\x1b[<0;55;2m")
	assertNextTakeover(t, gotTakeover, false)
	waitForOutputAfter(t, outputExpect{out: rc.out, offset: beforeResume, wants: []string{"● LIVE"}})
}

func assertNextTakeover(t *testing.T, ch <-chan protocol.TakeoverEvent, wantPaused bool) {
	t.Helper()
	select {
	case tk := <-ch:
		if tk.Space != "agent" || tk.Paused != wantPaused {
			t.Fatalf("TakeoverEvent = %+v, want {agent %v}", tk, wantPaused)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for TakeoverEvent paused=%v", wantPaused)
	}
}

func runFakeAgentSpaceSession(ctx context.Context, vs *serve.ViewingSession, chans fakeAgentChans) error {
	state := protocol.WorkspaceState{
		FocusedPageID: "agent-1",
		Pages: []protocol.PageSummary{
			{PageID: "user-1", Space: "user", Kind: protocol.WorkspaceUser, Title: "Home", URL: "https://home.test"},
			{PageID: "agent-1", Space: "agent", Kind: protocol.WorkspaceAgent, Title: "Task", URL: "https://agent.test", Width: 1200, Height: 600},
		},
	}
	if err := vs.Session.SendControl(ctx, protocol.ControlMessage{
		Type: protocol.MessageTypeWorkspaceState, WorkspaceState: &state,
	}); err != nil {
		return err
	}
	if err := sendSingleBlueFrame(ctx, vs, image.Pt(1200, 600)); err != nil {
		return err
	}
	for {
		msg, err := vs.Session.RecvControl(ctx)
		if err != nil {
			return err
		}
		if msg.Type == protocol.MessageTypeMouse && msg.Mouse != nil {
			chans.mouse <- *msg.Mouse
		}
		if msg.Type == protocol.MessageTypeTakeover && msg.Takeover != nil {
			chans.takeover <- *msg.Takeover
			state.Pages[1].AgentPaused = msg.Takeover.Paused
			_ = vs.Session.SendControl(ctx, protocol.ControlMessage{
				Type: protocol.MessageTypeWorkspaceState, WorkspaceState: &state,
			})
		}
	}
}

func sendSingleBlueFrame(ctx context.Context, vs *serve.ViewingSession, size image.Point) error {
	enc, err := media.NewFFmpegEncoder(media.EncoderConfig{
		Codec: media.Codec(vs.ServerHello.Codec), Width: size.X, Height: size.Y, FPS: 15,
	})
	if err != nil {
		return err
	}
	defer enc.Close()

	pkt, err := enc.Encode(&media.Frame{
		Width: size.X, Height: size.Y, Stride: size.X * 4, Format: media.PixelFormatRGBA,
		Data: makeSolidBlueRGBA(size.X, size.Y),
	})
	if err != nil {
		return err
	}
	return vs.Session.SendVideo(ctx, transport.VideoPacket{
		Codec: string(pkt.Codec), Data: pkt.Data, Timestamp: pkt.Timestamp, KeyFrame: pkt.KeyFrame,
	})
}

func waitForLetterboxedBlueFrame(t *testing.T, out *syncBuffer, want image.Point) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, f := range decodeAllKittyFrames(out.String()) {
			if f.width != want.X || f.height != want.Y || len(f.rgba) != want.X*want.Y*4 {
				continue
			}
			topIdx := (10*f.width + f.width/2) * 4
			midIdx := ((f.height/2)*f.width + f.width/2) * 4
			botIdx := ((f.height-10)*f.width + f.width/2) * 4
			topBlack := f.rgba[topIdx] < 15 && f.rgba[topIdx+1] < 15 && f.rgba[topIdx+2] < 15
			botBlack := f.rgba[botIdx] < 15 && f.rgba[botIdx+1] < 15 && f.rgba[botIdx+2] < 15
			if topBlack && botBlack && isBlueRGB(f.rgba[midIdx], f.rgba[midIdx+1], f.rgba[midIdx+2]) {
				return
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %dx%d letterboxed blue Kitty frame", want.X, want.Y)
}

func waitForPillarboxedBlueFrame(t *testing.T, out *syncBuffer, want image.Point) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, f := range decodeAllKittyFrames(out.String()) {
			if f.width != want.X || f.height != want.Y || len(f.rgba) != want.X*want.Y*4 {
				continue
			}
			leftIdx := ((f.height/2)*f.width + 20) * 4
			midIdx := ((f.height/2)*f.width + f.width/2) * 4
			rightIdx := ((f.height/2)*f.width + (f.width - 20)) * 4
			leftBlack := f.rgba[leftIdx] < 15 && f.rgba[leftIdx+1] < 15 && f.rgba[leftIdx+2] < 15
			rightBlack := f.rgba[rightIdx] < 15 && f.rgba[rightIdx+1] < 15 && f.rgba[rightIdx+2] < 15
			if leftBlack && rightBlack && isBlueRGB(f.rgba[midIdx], f.rgba[midIdx+1], f.rgba[midIdx+2]) {
				return
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %dx%d pillarboxed blue Kitty frame", want.X, want.Y)
}

func TestClientCtrlCShowsQuitToastAndCtrlQExitsCleanly(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess build test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	keyCh := make(chan protocol.KeyEvent, 8)
	env := newAttachTestEnv(t, ctx)
	daemon, err := serve.NewDaemon(serve.DaemonConfig{
		SocketPath: env.sockPath,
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
	dCtx, dCancel := context.WithCancel(ctx)
	dDone := make(chan error, 1)
	go func() { dDone <- daemon.Run(dCtx) }()
	stopDaemon := sync.OnceFunc(func() { dCancel(); <-dDone })
	t.Cleanup(stopDaemon)
	<-daemon.Ready()

	inR, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
	var out syncBuffer

	client := attach.NewClient(attach.Config{
		Host:       "toast-host",
		SSHBin:     env.sshHelper,
		RemoteBin:  env.binPath,
		SocketPath: env.sockPath,
		Stdin:      inR,
		Stdout:     &out,
		WinSize:    newFakeWinSizeSource(term.WinSize{Cols: 90, Rows: 24, WidthPx: 900, HeightPx: 480}),
	})
	t.Cleanup(func() { _ = client.Close() })

	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(ctx) }()

	waitForProbeOutput(t, &out)
	_, _ = inW.Write([]byte{0x03})

	select {
	case got := <-keyCh:
		if got.Key != "c" || got.Modifiers != protocol.ModCtrl {
			t.Fatalf("forwarded key = %+v, want Ctrl+c", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for forwarded Ctrl+C")
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(out.String(), "Ctrl+Q to quit") {
		time.Sleep(15 * time.Millisecond)
	}
	if !strings.Contains(out.String(), "Ctrl+Q to quit") {
		t.Fatalf("expected Ctrl+Q quit toast in top bar output, got %q", out.String())
	}

	_, _ = inW.Write([]byte("\x1b[113;5u"))
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("client.Run() after Ctrl+Q error = %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for client.Run() to exit on Ctrl+Q")
	}

	stopDaemon()

	select {
	case leaked := <-keyCh:
		t.Fatalf("Ctrl+Q leaked to remote server: %+v", leaked)
	default:
	}
}

func TestClientClipboardEmitsOSC52CopiedToastAndPreservesEmptyCtrlCHint(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess build test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	env := newAttachTestEnv(t, ctx)
	startFakeClipboardDaemon(t, ctx, env.sockPath)

	inR, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
	var out syncBuffer

	client := attach.NewClient(attach.Config{
		Host:       "clip-host",
		SSHBin:     env.sshHelper,
		RemoteBin:  env.binPath,
		SocketPath: env.sockPath,
		Stdin:      inR,
		Stdout:     &out,
		WinSize:    newFakeWinSizeSource(term.WinSize{Cols: 90, Rows: 24, WidthPx: 900, HeightPx: 480}),
	})
	t.Cleanup(func() { _ = client.Close() })

	runCtx, runCancel := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(runCtx) }()

	waitForProbeOutput(t, &out)

	beforeFirstCopy := out.Len()
	_, _ = inW.Write([]byte{0x03})
	waitForOutputAfter(t, outputExpect{
		out:    &out,
		offset: beforeFirstCopy,
		wants:  []string{"\x1b]52;c;Y29waWVkIOS4reaWhw==\x07", "Copied"},
	})
	time.Sleep(250 * time.Millisecond)
	if strings.Contains(out.String()[beforeFirstCopy:], "Ctrl+Q to quit") {
		t.Fatalf("Ctrl+C copy unexpectedly showed quit hint toast")
	}

	beforeEmptyCtrlC := out.Len()
	_, _ = inW.Write([]byte{0x03})
	waitForOutputAfter(t, outputExpect{
		out:    &out,
		offset: beforeEmptyCtrlC,
		wants:  []string{"Ctrl+Q to quit"},
	})
	if strings.Contains(out.String()[beforeEmptyCtrlC:], "\x1b]52;c;") {
		t.Fatalf("empty Ctrl+C unexpectedly emitted OSC 52")
	}

	beforeButtonCopy := out.Len()
	_, _ = io.WriteString(inW, "\x1b[<0;10;5M\x1b[<0;10;5m")
	waitForOutputAfter(t, outputExpect{
		out:    &out,
		offset: beforeButtonCopy,
		wants:  []string{"\x1b]52;c;YnRuIHRleHQ=\x07", "Copied"},
	})

	runCancel()
	if err := <-runDone; err != nil {
		t.Fatalf("client.Run() error = %v", err)
	}
}

func startFakeClipboardDaemon(t *testing.T, ctx context.Context, sockPath string) {
	t.Helper()
	daemon, err := serve.NewDaemon(serve.DaemonConfig{
		SocketPath: sockPath,
		OnSession: func(sessCtx context.Context, vs *serve.ViewingSession) error {
			ctrlCCount := 0
			for {
				msg, err := vs.Session.RecvControl(sessCtx)
				if err != nil {
					return err
				}
				if msg.Type == protocol.MessageTypeKey && msg.Key != nil && msg.Key.Key == "c" && msg.Key.Modifiers == protocol.ModCtrl {
					ctrlCCount++
					if ctrlCCount == 1 {
						_ = vs.Session.SendControl(sessCtx, protocol.ControlMessage{
							Type:      protocol.MessageTypeClipboard,
							Clipboard: &protocol.ClipboardEvent{Text: "copied 中文"},
						})
					}
				}
				if msg.Type == protocol.MessageTypeMouse && msg.Mouse != nil && msg.Mouse.Action == protocol.MouseUp {
					_ = vs.Session.SendControl(sessCtx, protocol.ControlMessage{
						Type:      protocol.MessageTypeClipboard,
						Clipboard: &protocol.ClipboardEvent{Text: "btn text"},
					})
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}
	runCtx, runCancel := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- daemon.Run(runCtx) }()
	t.Cleanup(func() { runCancel(); <-runDone })
	<-daemon.Ready()
}

func TestAttachMixedCodecVideoAndPNGPreservesFrameForAgentResizeRedraw(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess build test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	exactColor := color.RGBA{R: 25, G: 220, B: 140, A: 255}
	sendPNG := make(chan struct{}, 1)
	gotIdleLossless := make(chan bool, 1)

	env := newAttachTestEnv(t, ctx)
	daemon, err := serve.NewDaemon(serve.DaemonConfig{
		SocketPath: env.sockPath,
		OnSession: func(sessCtx context.Context, vs *serve.ViewingSession) error {
			gotIdleLossless <- vs.ClientHello.IdleLossless && vs.ServerHello.IdleLossless
			state := protocol.WorkspaceState{
				FocusedPageID: "agent-1",
				Pages: []protocol.PageSummary{
					{PageID: "agent-1", Space: "agent", Kind: protocol.WorkspaceAgent, Title: "Task", URL: "https://agent.test", Width: 1200, Height: 600},
				},
			}
			if err := vs.Session.SendControl(sessCtx, protocol.ControlMessage{
				Type: protocol.MessageTypeWorkspaceState, WorkspaceState: &state,
			}); err != nil {
				return err
			}
			if err := sendSingleBlueFrame(sessCtx, vs, image.Pt(1200, 600)); err != nil {
				return err
			}
			select {
			case <-sendPNG:
			case <-sessCtx.Done():
				return nil
			}
			pngBytes := encodeSolidRGBAAsPNG(t, image.Pt(1200, 600), exactColor)
			if err := vs.Session.SendVideo(sessCtx, transport.VideoPacket{
				Codec:     string(media.CodecPNG),
				Data:      pngBytes,
				Timestamp: 200 * time.Millisecond,
				KeyFrame:  true,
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
	dCtx, dCancel := context.WithCancel(ctx)
	dDone := make(chan error, 1)
	go func() { dDone <- daemon.Run(dCtx) }()
	t.Cleanup(func() { dCancel(); <-dDone })
	<-daemon.Ready()

	runCtx, runCancel := context.WithCancel(ctx)
	rc := startRunningAttachClient(t, runCtx, env, term.WinSize{Cols: 60, Rows: 20, WidthPx: 600, HeightPx: 400})

	select {
	case ok := <-gotIdleLossless:
		if !ok {
			t.Fatal("remote lossy session did not negotiate IdleLossless=true")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for handshake")
	}

	waitForLetterboxedBlueFrame(t, rc.out, image.Pt(600, 360))

	// Send lossless PNG refinement in the same Viewing Session and verify exact canvas color.
	sendPNG <- struct{}{}
	waitForFramedExactColor(t, rc.out, framedColorExpect{size: image.Pt(600, 360), color: exactColor, layout: "letterbox"})

	// Resize without any new server frame: Viewer must redraw cached lossless PNG with Agent Space aspect-fit.
	rc.winSrc.push(term.WinSize{Cols: 100, Rows: 17, WidthPx: 1000, HeightPx: 340})
	waitForFramedExactColor(t, rc.out, framedColorExpect{size: image.Pt(1000, 300), color: exactColor, layout: "pillarbox"})

	runCancel()
	if err := <-rc.runDone; err != nil {
		t.Fatalf("client.Run() shutdown error = %v", err)
	}
}

func encodeSolidRGBAAsPNG(t *testing.T, size image.Point, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, size.X, size.Y))
	for y := range size.Y {
		for x := range size.X {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode() error = %v", err)
	}
	return buf.Bytes()
}

type framedColorExpect struct {
	size   image.Point
	color  color.RGBA
	layout string
}

func waitForFramedExactColor(t *testing.T, out *syncBuffer, want framedColorExpect) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, f := range decodeAllKittyFrames(out.String()) {
			if f.width != want.size.X || f.height != want.size.Y || len(f.rgba) != want.size.X*want.size.Y*4 {
				continue
			}
			midIdx := ((f.height/2)*f.width + f.width/2) * 4
			midMatch := f.rgba[midIdx] == want.color.R && f.rgba[midIdx+1] == want.color.G && f.rgba[midIdx+2] == want.color.B
			if !midMatch {
				continue
			}
			if want.layout == "letterbox" {
				topIdx := (10*f.width + f.width/2) * 4
				botIdx := ((f.height-10)*f.width + f.width/2) * 4
				if f.rgba[topIdx] < 15 && f.rgba[botIdx] < 15 {
					return
				}
			} else {
				leftIdx := ((f.height/2)*f.width + 20) * 4
				rightIdx := ((f.height/2)*f.width + (f.width - 20)) * 4
				if f.rgba[leftIdx] < 15 && f.rgba[rightIdx] < 15 {
					return
				}
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %dx%d exact color %v (%s)", want.size.X, want.size.Y, want.color, want.layout)
}
