package attach_test

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/attach"
	"github.com/lw396/termcast-browser/internal/config"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/serve"
	"github.com/lw396/termcast-browser/internal/term"
)

func TestAttachSettingsModalPageZoomUserAndAgentSpace(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "settings-zoom.sock")
	switchAgentCh := make(chan struct{}, 1)
	ctrlCh := make(chan protocol.ControlMessage, 32)
	startZoomSettingsDaemon(t, ctx, sockPath, switchAgentCh, ctrlCh)

	inR, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
	out := &syncBuffer{}

	runCtx, runCancel := context.WithCancel(ctx)
	client := attach.NewClient(attach.Config{
		SocketPath: sockPath,
		Stdin:      inR,
		Stdout:     out,
		WinSize:    newFakeWinSizeSource(term.WinSize{Cols: 80, Rows: 24, WidthPx: 800, HeightPx: 480}),
	})
	t.Cleanup(func() { _ = client.Close() })

	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(runCtx) }()

	waitForMatchingKittyBlueFrame(t, out)

	openOff := out.Len()
	_, _ = io.WriteString(inW, "\x1b[44;5u")
	waitForOutputAfter(t, outputExpect{
		out:    out,
		offset: openOff,
		wants:  []string{"Preferences", "Page Zoom", "‹ 100% ›"},
	})

	// Keyboard ArrowRight steps Page Zoom in (100% -> 125%).
	zoomInOff := out.Len()
	_, _ = io.WriteString(inW, "\x1b[C")
	msg := waitForControlMessage(t, ctrlCh, protocol.MessageTypeZoom)
	if msg.Zoom == nil || msg.Zoom.Action != protocol.ZoomIn {
		t.Fatalf("ArrowRight zoom msg = %+v, want ZoomIn", msg.Zoom)
	}
	waitForOutputAfter(t, outputExpect{out: out, offset: zoomInOff, wants: []string{"‹ 125% ›"}})

	// Keyboard '0' resets Page Zoom to 100%.
	resetOff := out.Len()
	_, _ = io.WriteString(inW, "0")
	msg = waitForControlMessage(t, ctrlCh, protocol.MessageTypeZoom)
	if msg.Zoom == nil || msg.Zoom.Action != protocol.ZoomReset {
		t.Fatalf("'0' zoom msg = %+v, want ZoomReset", msg.Zoom)
	}
	waitForOutputAfter(t, outputExpect{out: out, offset: resetOff, wants: []string{"‹ 100% ›"}})

	// Mouse click on › steps ZoomIn; click on value 125% resets to 100%; click on ‹ steps ZoomOut.
	zoomRow, zoomStart := locateModalText(out.String()[resetOff:], "‹ 100% ›")
	if zoomRow == 0 || zoomStart == 0 {
		t.Fatal("could not locate ‹ 100% › stepper in Settings Modal")
	}
	clickInOff := out.Len()
	_, _ = io.WriteString(inW, fmt.Sprintf("\x1b[<0;%d;%dM\x1b[<0;%d;%dm", zoomStart+7, zoomRow, zoomStart+7, zoomRow))
	msg = waitForControlMessage(t, ctrlCh, protocol.MessageTypeZoom)
	if msg.Zoom == nil || msg.Zoom.Action != protocol.ZoomIn {
		t.Fatalf("click › zoom msg = %+v, want ZoomIn", msg.Zoom)
	}
	waitForOutputAfter(t, outputExpect{out: out, offset: clickInOff, wants: []string{"‹ 125% ›"}})

	zoomRow2, zoomStart2 := locateModalText(out.String()[clickInOff:], "‹ 125% ›")
	if zoomRow2 == 0 || zoomStart2 == 0 {
		t.Fatal("could not locate ‹ 125% › stepper in Settings Modal")
	}
	clickResetOff := out.Len()
	_, _ = io.WriteString(inW, fmt.Sprintf("\x1b[<0;%d;%dM\x1b[<0;%d;%dm", zoomStart2+3, zoomRow2, zoomStart2+3, zoomRow2))
	msg = waitForControlMessage(t, ctrlCh, protocol.MessageTypeZoom)
	if msg.Zoom == nil || msg.Zoom.Action != protocol.ZoomReset {
		t.Fatalf("click value zoom msg = %+v, want ZoomReset", msg.Zoom)
	}
	waitForOutputAfter(t, outputExpect{out: out, offset: clickResetOff, wants: []string{"‹ 100% ›"}})

	clickOutOff := out.Len()
	_, _ = io.WriteString(inW, fmt.Sprintf("\x1b[<0;%d;%dM\x1b[<0;%d;%dm", zoomStart, zoomRow, zoomStart, zoomRow))
	msg = waitForControlMessage(t, ctrlCh, protocol.MessageTypeZoom)
	if msg.Zoom == nil || msg.Zoom.Action != protocol.ZoomOut {
		t.Fatalf("click ‹ zoom msg = %+v, want ZoomOut", msg.Zoom)
	}
	waitForOutputAfter(t, outputExpect{out: out, offset: clickOutOff, wants: []string{"‹ 90% ›"}})

	// Switch Focused Page to Agent Space while modal is open: zoom becomes read-only and sends no messages.
	agentOff := out.Len()
	switchAgentCh <- struct{}{}
	waitForOutputAfter(t, outputExpect{
		out:    out,
		offset: agentOff,
		wants:  []string{"Agent Space (research)", "User Space only"},
	})
	_, _ = io.WriteString(inW, fmt.Sprintf("\x1b[C\x1b[D\r 0\x1b[<0;%d;%dM\x1b[<0;%d;%dm", zoomStart+3, zoomRow, zoomStart+3, zoomRow))
	time.Sleep(150 * time.Millisecond)
	assertNoControlMessages(t, ctrlCh, "zoom attempts on Agent Space page")

	runCancel()
	waitForRunExit(t, runDone, "context cancel")
}

func TestAttachSettingsModalDPRUpdateResizeAndPersist(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "settings-dpr.sock")
	cfgPath := filepath.Join(t.TempDir(), "nested", "config.json")
	ctrlCh := make(chan protocol.ControlMessage, 32)
	startSettingsTestDaemon(t, ctx, sockPath, make(chan struct{}), ctrlCh)

	inR, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
	out := &syncBuffer{}

	runCtx, runCancel := context.WithCancel(ctx)
	client := attach.NewClient(attach.Config{
		SocketPath:  sockPath,
		ConfigPath:  cfgPath,
		Preferences: config.Defaults(),
		Stdin:       inR,
		Stdout:      out,
		WinSize:     newFakeWinSizeSource(term.WinSize{Cols: 80, Rows: 24, WidthPx: 800, HeightPx: 480}),
	})
	t.Cleanup(func() { _ = client.Close() })

	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(runCtx) }()

	waitForMatchingKittyBlueFrame(t, out)

	openOff := out.Len()
	_, _ = io.WriteString(inW, "\x1b[44;5u")
	waitForOutputAfter(t, outputExpect{
		out:    out,
		offset: openOff,
		wants:  []string{"DPR", "‹ auto ›", "800×440 (1x)"},
	})

	// Select DPR row via ArrowDown, then step auto -> 1 -> 1.5 -> 2 via ArrowRight, Enter, Space.
	_, _ = io.WriteString(inW, "\x1b[B")
	step1Off := out.Len()
	_, _ = io.WriteString(inW, "\x1b[C")
	assertResizeAndSavedDPR(t, resizeDPRCheck{
		ctrlCh: ctrlCh, out: out, offset: step1Off, cfgPath: cfgPath,
		wantDPR: "1", wantVP: protocol.Viewport{Width: 800, Height: 440, DeviceScaleFactor: 1},
		wantTexts: []string{"‹ 1 ›", "800×440 (1x)", "Saved"},
	})

	step2Off := out.Len()
	_, _ = io.WriteString(inW, "\r")
	assertResizeAndSavedDPR(t, resizeDPRCheck{
		ctrlCh: ctrlCh, out: out, offset: step2Off, cfgPath: cfgPath,
		wantDPR: "1.5", wantVP: protocol.Viewport{Width: 533, Height: 293, DeviceScaleFactor: 1.5},
		wantTexts: []string{"‹ 1.5 ›", "533×293 (1.5x)", "Saved"},
	})

	step3Off := out.Len()
	_, _ = io.WriteString(inW, " ")
	assertResizeAndSavedDPR(t, resizeDPRCheck{
		ctrlCh: ctrlCh, out: out, offset: step3Off, cfgPath: cfgPath,
		wantDPR: "2", wantVP: protocol.Viewport{Width: 400, Height: 220, DeviceScaleFactor: 2},
		wantTexts: []string{"‹ 2 ›", "400×220 (2x)", "Saved"},
	})

	// Mouse click on › advances 2 -> 3.
	dprRow, dprStart := locateModalText(out.String()[step3Off:], "‹ 2 ›")
	if dprRow == 0 || dprStart == 0 {
		t.Fatal("could not locate ‹ 2 › DPR stepper")
	}
	step4Off := out.Len()
	_, _ = io.WriteString(inW, fmt.Sprintf("\x1b[<0;%d;%dM\x1b[<0;%d;%dm", dprStart+4, dprRow, dprStart+4, dprRow))
	assertResizeAndSavedDPR(t, resizeDPRCheck{
		ctrlCh: ctrlCh, out: out, offset: step4Off, cfgPath: cfgPath,
		wantDPR: "3", wantVP: protocol.Viewport{Width: 267, Height: 147, DeviceScaleFactor: 3},
		wantTexts: []string{"‹ 3 ›", "267×147 (3x)", "Saved"},
	})

	// Mouse click on value '3' wraps 3 -> auto.
	step5Off := out.Len()
	_, _ = io.WriteString(inW, fmt.Sprintf("\x1b[<0;%d;%dM\x1b[<0;%d;%dm", dprStart+2, dprRow, dprStart+2, dprRow))
	assertResizeAndSavedDPR(t, resizeDPRCheck{
		ctrlCh: ctrlCh, out: out, offset: step5Off, cfgPath: cfgPath,
		wantDPR: "auto", wantVP: protocol.Viewport{Width: 800, Height: 440, DeviceScaleFactor: 1},
		wantTexts: []string{"‹ auto ›", "800×440 (1x)", "Saved"},
	})

	// ArrowLeft reverse-wraps auto -> 3.
	step6Off := out.Len()
	_, _ = io.WriteString(inW, "\x1b[D")
	assertResizeAndSavedDPR(t, resizeDPRCheck{
		ctrlCh: ctrlCh, out: out, offset: step6Off, cfgPath: cfgPath,
		wantDPR: "3", wantVP: protocol.Viewport{Width: 267, Height: 147, DeviceScaleFactor: 3},
		wantTexts: []string{"‹ 3 ›", "267×147 (3x)", "Saved"},
	})

	runCancel()
	waitForRunExit(t, runDone, "context cancel")
}

func TestAttachSettingsModalGraphicsModeSwitchRestoreProbedAndPersist(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "settings-gfx.sock")
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	ctrlCh := make(chan protocol.ControlMessage, 32)
	startSettingsTestDaemon(t, ctx, sockPath, make(chan struct{}), ctrlCh)

	inR, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
	out := &syncBuffer{}

	// Respond to Kitty graphics probe: reject SHM (i=31), accept File (i=32).
	go func() {
		_, _ = io.WriteString(inW, "\x1b_Gi=31;ENOENT\x1b\\\x1b_Gi=32;OK\x1b\\")
	}()

	prefs := config.Defaults()
	prefs.GraphicsMode = config.GraphicsModeInline

	runCtx, runCancel := context.WithCancel(ctx)
	client := attach.NewClient(attach.Config{
		SocketPath:   sockPath,
		ConfigPath:   cfgPath,
		Preferences:  prefs,
		GraphicsMode: term.GraphicsModeInline,
		Stdin:        inR,
		Stdout:       out,
		WinSize:      newFakeWinSizeSource(term.WinSize{Cols: 80, Rows: 24, WidthPx: 800, HeightPx: 480}),
	})
	t.Cleanup(func() { _ = client.Close() })

	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(runCtx) }()

	// Initial render honors explicit inline override (t=d,o=z) while preserving probed file mode.
	waitForMatchingKittyBlueFrame(t, out)

	openOff := out.Len()
	_, _ = io.WriteString(inW, "\x1b[44;5u")
	waitForOutputAfter(t, outputExpect{
		out:    out,
		offset: openOff,
		wants:  []string{"Kitty Graphics", "‹ inline ›"},
	})

	// Navigate down twice (j, j) from Page Zoom -> DPR -> Kitty Graphics, then step inline -> auto.
	_, _ = io.WriteString(inW, "jj")
	autoOff := out.Len()
	_, _ = io.WriteString(inW, "\x1b[C")
	waitForOutputAfter(t, outputExpect{
		out:    out,
		offset: autoOff,
		wants:  []string{"‹ auto › (file)", "file", "Saved"},
	})
	assertSavedGraphicsMode(t, cfgPath, config.GraphicsModeAuto)

	// Close modal: cached frame must render using restored probed file mode (t=f).
	closeFileOff := out.Len()
	_, _ = io.WriteString(inW, "\x1b[27u")
	waitForOutputAfter(t, outputExpect{
		out:    out,
		offset: closeFileOff,
		wants:  []string{"\x1b_Ga=T,", ",t=f,"},
	})

	// Re-open modal and click ‹ on Kitty Graphics stepper: auto -> inline.
	reopenOff := out.Len()
	_, _ = io.WriteString(inW, "\x1b[44;5u")
	waitForOutputAfter(t, outputExpect{out: out, offset: reopenOff, wants: []string{"‹ auto › (file)"}})
	gfxRow, gfxStart := locateModalText(out.String()[reopenOff:], "‹ auto › (file)")
	if gfxRow == 0 || gfxStart == 0 {
		t.Fatal("could not locate ‹ auto › (file) graphics stepper")
	}
	inlineOff := out.Len()
	_, _ = io.WriteString(inW, fmt.Sprintf("\x1b[<0;%d;%dM\x1b[<0;%d;%dm", gfxStart, gfxRow, gfxStart, gfxRow))
	waitForOutputAfter(t, outputExpect{
		out:    out,
		offset: inlineOff,
		wants:  []string{"‹ inline ›", "Saved"},
	})
	assertSavedGraphicsMode(t, cfgPath, config.GraphicsModeInline)

	// Close modal: cached frame renders using inline mode (t=d,o=z).
	closeInlineOff := out.Len()
	_, _ = io.WriteString(inW, "\x1b[27u")
	waitForOutputAfter(t, outputExpect{
		out:    out,
		offset: closeInlineOff,
		wants:  []string{"\x1b_Ga=T,", ",t=d,o=z,"},
	})

	// Re-open modal and step inline -> file -> shm via ArrowLeft, then reset to auto via '0'.
	reopen2Off := out.Len()
	_, _ = io.WriteString(inW, "\x1b[44;5u")
	waitForOutputAfter(t, outputExpect{out: out, offset: reopen2Off, wants: []string{"‹ inline ›"}})

	fileStepOff := out.Len()
	_, _ = io.WriteString(inW, "\x1b[D")
	waitForOutputAfter(t, outputExpect{out: out, offset: fileStepOff, wants: []string{"‹ file ›", "Saved"}})
	assertSavedGraphicsMode(t, cfgPath, config.GraphicsModeFile)

	shmStepOff := out.Len()
	_, _ = io.WriteString(inW, "\x1b[D")
	waitForOutputAfter(t, outputExpect{out: out, offset: shmStepOff, wants: []string{"‹ shm ›", "Saved"}})
	assertSavedGraphicsMode(t, cfgPath, config.GraphicsModeSHM)

	resetAutoOff := out.Len()
	_, _ = io.WriteString(inW, "0")
	waitForOutputAfter(t, outputExpect{out: out, offset: resetAutoOff, wants: []string{"‹ auto › (file)", "Saved"}})
	assertSavedGraphicsMode(t, cfgPath, config.GraphicsModeAuto)

	assertNoControlMessages(t, ctrlCh, "graphics mode switches must not send daemon control messages")

	runCancel()
	waitForRunExit(t, runDone, "context cancel")
}

func TestAttachSettingsModalConfigSaveFailureIsNonFatal(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "settings-save-err.sock")
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile(blocker) error = %v", err)
	}
	badCfgPath := filepath.Join(blocker, "config.json")

	ctrlCh := make(chan protocol.ControlMessage, 32)
	startSettingsTestDaemon(t, ctx, sockPath, make(chan struct{}), ctrlCh)

	inR, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
	out := &syncBuffer{}

	runCtx, runCancel := context.WithCancel(ctx)
	client := attach.NewClient(attach.Config{
		SocketPath:  sockPath,
		ConfigPath:  badCfgPath,
		Preferences: config.Defaults(),
		Stdin:       inR,
		Stdout:      out,
		WinSize:     newFakeWinSizeSource(term.WinSize{Cols: 80, Rows: 24, WidthPx: 800, HeightPx: 480}),
	})
	t.Cleanup(func() { _ = client.Close() })

	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(runCtx) }()

	waitForMatchingKittyBlueFrame(t, out)

	openOff := out.Len()
	_, _ = io.WriteString(inW, "\x1b[44;5u")
	waitForOutputAfter(t, outputExpect{out: out, offset: openOff, wants: []string{"DPR", "‹ auto ›"}})

	// Select DPR and change to 1: resize still applies, error surfaces in modal footer without crashing.
	errOff := out.Len()
	_, _ = io.WriteString(inW, "\x1b[B\x1b[C")
	msg := waitForControlMessage(t, ctrlCh, protocol.MessageTypeResize)
	if msg.Resize == nil || msg.Resize.DeviceScaleFactor != 1 {
		t.Fatalf("resize msg after save error = %+v, want DPR=1", msg.Resize)
	}
	waitForOutputAfter(t, outputExpect{
		out:    out,
		offset: errOff,
		wants:  []string{"‹ 1 ›", "Save failed:"},
	})

	// Closing modal restores canvas and leaves Viewing Session interactive.
	closeOff := out.Len()
	_, _ = io.WriteString(inW, "\x1b[27u")
	waitForOutputAfter(t, outputExpect{out: out, offset: closeOff, wants: []string{"\x1b_Ga=T,"}})

	_, _ = io.WriteString(inW, "x")
	keyMsg := waitForControlMessage(t, ctrlCh, protocol.MessageTypeKey)
	if keyMsg.Key == nil || keyMsg.Key.Key != "x" {
		t.Fatalf("post-error canvas key = %+v, want 'x'", keyMsg.Key)
	}

	// Reopening modal starts with default footer hint (stale error cleared on close).
	reopenOff := out.Len()
	_, _ = io.WriteString(inW, "\x1b[44;5u")
	waitForOutputAfter(t, outputExpect{
		out:    out,
		offset: reopenOff,
		wants:  []string{"‹ 1 ›", "↑/↓ Select"},
	})

	runCancel()
	waitForRunExit(t, runDone, "context cancel")
}

func TestAttachSettingsModalCustomDPRAndUpDownNavigation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "settings-custom-dpr.sock")
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	ctrlCh := make(chan protocol.ControlMessage, 32)
	startSettingsTestDaemon(t, ctx, sockPath, make(chan struct{}), ctrlCh)

	inR, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
	out := &syncBuffer{}

	runCtx, runCancel := context.WithCancel(ctx)
	client := attach.NewClient(attach.Config{
		SocketPath: sockPath,
		ConfigPath: cfgPath,
		DPR:        2.5,
		Stdin:      inR,
		Stdout:     out,
		WinSize:    newFakeWinSizeSource(term.WinSize{Cols: 80, Rows: 24, WidthPx: 800, HeightPx: 480}),
	})
	t.Cleanup(func() { _ = client.Close() })

	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(runCtx) }()

	waitForMatchingKittyBlueFrame(t, out)

	openOff := out.Len()
	_, _ = io.WriteString(inW, "\x1b[44;5u")
	waitForOutputAfter(t, outputExpect{
		out:    out,
		offset: openOff,
		wants:  []string{"DPR", "‹ 2.5 ›", "320×176 (2.5x)"},
	})

	// Wrap up with k (Page Zoom -> Kitty Graphics), then ArrowUp (Kitty Graphics -> DPR), step 2.5 -> 3.
	stepUpOff := out.Len()
	_, _ = io.WriteString(inW, "k\x1b[A\x1b[C")
	assertResizeAndSavedDPR(t, resizeDPRCheck{
		ctrlCh: ctrlCh, out: out, offset: stepUpOff, cfgPath: cfgPath,
		wantDPR: "3", wantVP: protocol.Viewport{Width: 267, Height: 147, DeviceScaleFactor: 3},
		wantTexts: []string{"‹ 3 ›", "267×147 (3x)", "Saved"},
	})

	// Press '0' on DPR to reset to auto.
	resetOff := out.Len()
	_, _ = io.WriteString(inW, "0")
	assertResizeAndSavedDPR(t, resizeDPRCheck{
		ctrlCh: ctrlCh, out: out, offset: resetOff, cfgPath: cfgPath,
		wantDPR: "auto", wantVP: protocol.Viewport{Width: 800, Height: 440, DeviceScaleFactor: 1},
		wantTexts: []string{"‹ auto › (1x)", "Saved"},
	})

	runCancel()
	waitForRunExit(t, runDone, "context cancel")
}

type resizeDPRCheck struct {
	ctrlCh    <-chan protocol.ControlMessage
	out       *syncBuffer
	offset    int
	cfgPath   string
	wantDPR   string
	wantVP    protocol.Viewport
	wantTexts []string
}

func assertResizeAndSavedDPR(t *testing.T, c resizeDPRCheck) {
	t.Helper()
	msg := waitForControlMessage(t, c.ctrlCh, protocol.MessageTypeResize)
	if msg.Resize == nil || *msg.Resize != c.wantVP {
		t.Fatalf("resize msg = %+v, want %+v", msg.Resize, c.wantVP)
	}
	waitForOutputAfter(t, outputExpect{out: c.out, offset: c.offset, wants: c.wantTexts})
	loaded, warnings := config.Load(c.cfgPath)
	if len(warnings) > 0 {
		t.Fatalf("config.Load(%s) warnings = %v", c.cfgPath, warnings)
	}
	if loaded.DPR != c.wantDPR {
		t.Fatalf("saved config DPR = %q, want %q", loaded.DPR, c.wantDPR)
	}
}

func assertSavedGraphicsMode(t *testing.T, cfgPath, want string) {
	t.Helper()
	loaded, warnings := config.Load(cfgPath)
	if len(warnings) > 0 {
		t.Fatalf("config.Load(%s) warnings = %v", cfgPath, warnings)
	}
	if loaded.GraphicsMode != want {
		t.Fatalf("saved config GraphicsMode = %q, want %q", loaded.GraphicsMode, want)
	}
}

func startZoomSettingsDaemon(
	t *testing.T,
	ctx context.Context,
	sockPath string,
	switchAgentCh <-chan struct{},
	ctrlCh chan<- protocol.ControlMessage,
) {
	t.Helper()
	daemon, err := serve.NewDaemon(serve.DaemonConfig{
		SocketPath: sockPath,
		QUICAddr:   serve.QUICAddrOff,
		OnSession: func(sessCtx context.Context, vs *serve.ViewingSession) error {
			var mu sync.Mutex
			zoom := 1.0
			focusedID := "u1"
			sendState := func() {
				mu.Lock()
				z := zoom
				fid := focusedID
				mu.Unlock()
				_ = vs.Session.SendControl(sessCtx, protocol.ControlMessage{
					Type: protocol.MessageTypeWorkspaceState,
					WorkspaceState: &protocol.WorkspaceState{
						FocusedPageID: fid,
						Pages: []protocol.PageSummary{
							{PageID: "u1", Space: protocol.UserSpace, Kind: protocol.WorkspaceUser, Title: "Docs", URL: "https://docs.test", Zoom: z},
							{PageID: "a1", Space: "research", Kind: protocol.WorkspaceAgent, Title: "Agent", URL: "https://agent.test", Width: 1280, Height: 720},
						},
					},
				})
			}
			sendState()
			_ = sendRawColorFrame(sessCtx, vs.Session, makeSolidBlueRGBA(64, 48))

			go func() {
				select {
				case <-sessCtx.Done():
				case <-switchAgentCh:
					mu.Lock()
					focusedID = "a1"
					mu.Unlock()
					sendState()
				}
			}()

			for {
				msg, err := vs.Session.RecvControl(sessCtx)
				if err != nil {
					return err
				}
				select {
				case ctrlCh <- msg:
				default:
				}
				if msg.Type == protocol.MessageTypeZoom && msg.Zoom != nil {
					mu.Lock()
					isUser := focusedID == "u1"
					if isUser {
						switch msg.Zoom.Action {
						case protocol.ZoomIn:
							zoom = 1.25
						case protocol.ZoomOut:
							zoom = 0.9
						case protocol.ZoomReset:
							zoom = 1.0
						}
					}
					mu.Unlock()
					if isUser {
						sendState()
					}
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
	t.Cleanup(func() { cancel(); <-done })
	<-daemon.Ready()
}

func waitForControlMessage(t *testing.T, ch <-chan protocol.ControlMessage, wantType protocol.MessageType) protocol.ControlMessage {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case msg := <-ch:
			if msg.Type == wantType {
				return msg
			}
		case <-deadline:
			t.Fatalf("timed out waiting for control message %q", wantType)
		}
	}
}
