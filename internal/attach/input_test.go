package attach_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/attach"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/serve"
	"github.com/lw396/termcast-browser/internal/term"
)

func TestAttachTopBarAddressNavigationMultiTabAndHistory(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome + ffmpeg topbar attach test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()

	srv, getRedClicks := newTopBarColorServer(t)
	env := newAttachTestEnv(t, ctx)
	startBrowserDaemonForAttach(t, ctx, env.sockPath, srv.URL+"/red")
	rc := startRunningAttachClient(t, ctx, env, term.WinSize{Cols: 80, Rows: 24, WidthPx: 480, HeightPx: 320})

	waitForOutputContains(t, rc.out, "\x1b[1;1H", "\x1b[2;1H", "\x1b[3;1H", "Red Page")
	waitForKittyCenterColor(t, rc.out, isRedRGB)

	_, _ = io.WriteString(rc.inW, "\x1b[<0;2;2M\x1b[<0;2;2m\x1b[<0;40;2M\x1b[<0;40;2m\x1b[27u")
	time.Sleep(150 * time.Millisecond)
	if leaked := getRedClicks(); leaked != 0 {
		t.Fatalf("top bar clicks leaked to underlying webpage: clicks = %d", leaked)
	}

	exerciseTopBarNavAndTabs(t, rc, srv.URL)
	_, _ = io.WriteString(rc.inW, "\x1b[108;6u\x1b[92;5u")
	waitForRunExit(t, rc.runDone, "Ctrl+\\ in address bar")
}

func newTopBarColorServer(t *testing.T) (*httptest.Server, func() int) {
	t.Helper()
	var mu sync.Mutex
	var clicks int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/clicked":
			mu.Lock()
			clicks++
			mu.Unlock()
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
	t.Cleanup(srv.Close)
	return srv, func() int {
		mu.Lock()
		defer mu.Unlock()
		return clicks
	}
}

func exerciseTopBarNavAndTabs(t *testing.T, rc runningAttachClient, baseURL string) {
	t.Helper()
	_, _ = io.WriteString(rc.inW, "\x1b[108;6u"+baseURL+"/green\r")
	waitForOutputContains(t, rc.out, "Green Page")
	waitForKittyCenterColor(t, rc.out, isGreenRGB)

	_, _ = io.WriteString(rc.inW, "\x1b[<0;2;2M\x1b[<0;2;2m")
	waitForKittyCenterColor(t, rc.out, isRedRGB)

	_, _ = io.WriteString(rc.inW, "\x1b[<0;5;2M\x1b[<0;5;2m")
	waitForKittyCenterColor(t, rc.out, isGreenRGB)

	_, _ = io.WriteString(rc.inW, "\x1b[116;6u")
	waitForOutputContains(t, rc.out, "New Tab")
	_, _ = io.WriteString(rc.inW, "\x1b[108;6u"+baseURL+"/blue\r")
	waitForOutputContains(t, rc.out, "Blue Page")
	waitForKittyCenterColor(t, rc.out, isBlueRGB)

	_, _ = io.WriteString(rc.inW, "\x1b[9;5u")
	waitForKittyCenterColor(t, rc.out, isGreenRGB)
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

func TestAttachCoalescesBurstMouseWheels(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess build test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	wheelCh := make(chan protocol.MouseEvent, 8)
	env := newAttachTestEnv(t, ctx)
	startMouseCaptureDaemon(t, ctx, env.sockPath, wheelCh)

	inR, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
	var out syncBuffer

	client := attach.NewClient(attach.Config{
		Host:       "wheel-host",
		SSHBin:     env.sshHelper,
		RemoteBin:  env.binPath,
		SocketPath: env.sockPath,
		Stdin:      inR,
		Stdout:     &out,
		WinSize:    newFakeWinSizeSource(term.WinSize{Cols: 80, Rows: 24, WidthPx: 800, HeightPx: 480}),
	})
	t.Cleanup(func() { _ = client.Close() })

	runCtx, runCancel := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(runCtx) }()

	waitForProbeOutput(t, &out)
	_, _ = inW.Write([]byte("\x1b[<65;40;10M\x1b[<65;40;10M\x1b[<65;40;10M"))

	select {
	case got := <-wheelCh:
		if got.Action != protocol.MouseWheel || got.DeltaY != 360 {
			t.Fatalf("coalesced wheel = %+v, want MouseWheel DeltaY=360", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for coalesced wheel event")
	}

	runCancel()
	if err := <-runDone; err != nil {
		t.Fatalf("client.Run() error = %v", err)
	}
}

func startMouseCaptureDaemon(t *testing.T, ctx context.Context, sockPath string, mouseCh chan<- protocol.MouseEvent) {
	t.Helper()
	daemon, err := serve.NewDaemon(serve.DaemonConfig{
		SocketPath: sockPath,
		OnSession: func(sessCtx context.Context, vs *serve.ViewingSession) error {
			for {
				msg, err := vs.Session.RecvControl(sessCtx)
				if err != nil {
					return err
				}
				if msg.Type == protocol.MessageTypeMouse && msg.Mouse != nil {
					mouseCh <- *msg.Mouse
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
		t.Fatal("timed out waiting for mouse capture daemon")
	}
}

func TestAttachBracketedPasteSendsSinglePasteMessageAndKeepsAddressBarLocal(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess build test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	ctrlCh := make(chan protocol.ControlMessage, 16)
	env := newAttachTestEnv(t, ctx)
	startRawControlCaptureDaemon(t, ctx, env.sockPath, ctrlCh)

	inR, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
	var out syncBuffer

	client := attach.NewClient(attach.Config{
		Host:       "paste-host",
		SSHBin:     env.sshHelper,
		RemoteBin:  env.binPath,
		SocketPath: env.sockPath,
		Stdin:      inR,
		Stdout:     &out,
		WinSize:    newFakeWinSizeSource(term.WinSize{Cols: 80, Rows: 24, WidthPx: 800, HeightPx: 480}),
	})
	t.Cleanup(func() { _ = client.Close() })

	runCtx, runCancel := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(runCtx) }()

	waitForProbeOutput(t, &out)

	rawCanvasPaste := "hello\r\n世界 <>&\"'\rline3"
	wantCanvasPaste := "hello\n世界 <>&\"'\nline3"
	_, _ = io.WriteString(inW, "\x1b[200~"+rawCanvasPaste+"\x1b[201~")
	select {
	case got := <-ctrlCh:
		if got.Type != protocol.MessageTypePaste || got.Paste == nil || got.Paste.Text != wantCanvasPaste {
			t.Fatalf("canvas paste control = %+v, want MessageTypePaste %q", got, wantCanvasPaste)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for canvas paste control message")
	}

	_, _ = io.WriteString(inW, "\x1b[108;6u\x1b[200~https://example.test/pasted\x1b[201~\r")
	select {
	case got := <-ctrlCh:
		if got.Type != protocol.MessageTypeNavigate || got.Navigate == nil || got.Navigate.URL != "https://example.test/pasted" {
			t.Fatalf("address bar paste submit = %+v, want NavigateURL https://example.test/pasted", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for address bar navigate control message")
	}

	runCancel()
	if err := <-runDone; err != nil {
		t.Fatalf("client.Run() error = %v", err)
	}
}

func startRawControlCaptureDaemon(t *testing.T, ctx context.Context, sockPath string, ctrlCh chan<- protocol.ControlMessage) {
	t.Helper()
	daemon, err := serve.NewDaemon(serve.DaemonConfig{
		SocketPath: sockPath,
		OnSession: func(sessCtx context.Context, vs *serve.ViewingSession) error {
			for {
				msg, err := vs.Session.RecvControl(sessCtx)
				if err != nil {
					return err
				}
				ctrlCh <- msg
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

func TestAttachDPRMouseScalingAndZoomShortcuts(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess build test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	gotHello := make(chan protocol.Viewport, 1)
	gotMouse := make(chan protocol.MouseEvent, 4)
	gotZoom := make(chan protocol.ZoomAction, 4)
	env := newAttachTestEnv(t, ctx)

	daemon, err := serve.NewDaemon(serve.DaemonConfig{
		SocketPath: env.sockPath,
		OnSession: func(sessCtx context.Context, vs *serve.ViewingSession) error {
			gotHello <- vs.ClientHello.Viewport
			state := protocol.WorkspaceState{
				FocusedPageID: "user-1",
				Pages: []protocol.PageSummary{
					{PageID: "user-1", Space: protocol.UserSpace, Kind: protocol.WorkspaceUser, Title: "HiDPI", Width: 400, Height: 220},
				},
			}
			_ = vs.Session.SendControl(sessCtx, protocol.ControlMessage{
				Type: protocol.MessageTypeWorkspaceState, WorkspaceState: &state,
			})
			for {
				msg, err := vs.Session.RecvControl(sessCtx)
				if err != nil {
					return err
				}
				if msg.Type == protocol.MessageTypeMouse && msg.Mouse != nil {
					gotMouse <- *msg.Mouse
				}
				if msg.Type == protocol.MessageTypeZoom && msg.Zoom != nil {
					gotZoom <- msg.Zoom.Action
					if msg.Zoom.Action == protocol.ZoomIn {
						state.Pages[0].Width = 320
						state.Pages[0].Height = 176
						state.Pages[0].Zoom = 1.25
						_ = vs.Session.SendControl(sessCtx, protocol.ControlMessage{
							Type: protocol.MessageTypeWorkspaceState, WorkspaceState: &state,
						})
					}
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

	inR, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
	var out syncBuffer

	runCtx, runCancel := context.WithCancel(ctx)
	client := attach.NewClient(attach.Config{
		Host:       "hidpi-host",
		SSHBin:     env.sshHelper,
		RemoteBin:  env.binPath,
		SocketPath: env.sockPath,
		DPR:        2,
		Stdin:      inR,
		Stdout:     &out,
		WinSize:    newFakeWinSizeSource(term.WinSize{Cols: 80, Rows: 24, WidthPx: 800, HeightPx: 480}),
	})
	t.Cleanup(func() { _ = client.Close() })

	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(runCtx) }()

	select {
	case vp := <-gotHello:
		want := protocol.Viewport{Width: 400, Height: 220, DeviceScaleFactor: 2}
		if vp != want {
			t.Fatalf("ClientHello.Viewport = %+v, want %+v", vp, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ClientHello.Viewport")
	}

	waitForOutputContains(t, &out, "HiDPI")
	_, _ = io.WriteString(inW, "\x1b[<0;15;4M")
	select {
	case m := <-gotMouse:
		if m.X != 72.5 || m.Y != 15 {
			t.Fatalf("dpr=2 mouse = (%v, %v), want (72.5, 15)", m.X, m.Y)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for dpr=2 mouse click")
	}

	_, _ = io.WriteString(inW, "\x1b[61;5u")
	select {
	case act := <-gotZoom:
		if act != protocol.ZoomIn {
			t.Fatalf("zoom action = %q, want in", act)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for zoom in message")
	}
	waitForOutputContains(t, &out, "Zoom 125%")

	_, _ = io.WriteString(inW, "\x1b[<0;15;4M")
	select {
	case m := <-gotMouse:
		if m.X != 58 || m.Y != 12 {
			t.Fatalf("zoomed 125%% mouse = (%v, %v), want (58, 12)", m.X, m.Y)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for zoomed mouse click")
	}

	runCancel()
	if err := <-runDone; err != nil {
		t.Fatalf("client.Run() error = %v", err)
	}
}
