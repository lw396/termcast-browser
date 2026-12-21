package attach_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync/atomic"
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

func TestAttachSettingsModalCodecSwitchImmediateReconnectAndPreserveFocus(t *testing.T) {
	if _, err := media.DiscoverFFmpeg(); err != nil {
		t.Skipf("ffmpeg unavailable: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "s.sock")
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	helloCodecCh := make(chan string, 8)
	selectedPageCh := make(chan string, 8)
	var connNum atomic.Int32

	pages := []protocol.PageSummary{
		{PageID: "page-a", Space: protocol.UserSpace, Kind: protocol.WorkspaceUser, Title: "Tab A", URL: "https://a.test"},
		{PageID: "page-b", Space: protocol.UserSpace, Kind: protocol.WorkspaceUser, Title: "Tab B", URL: "https://b.test"},
	}

	ipc := serve.NewIPCServer(sockPath)
	srvCtx, srvCancel := context.WithCancel(ctx)
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- ipc.Serve(srvCtx, func(connCtx context.Context, conn net.Conn) {
			n := connNum.Add(1)
			var negotiated string
			res, err := transport.ServerHandshake(connCtx, conn, func(ch protocol.ClientHello) protocol.ServerHello {
				negotiated = string(media.NegotiateCodec(ch.Codecs, media.CodecRaw))
				select {
				case helloCodecCh <- negotiated:
				case <-connCtx.Done():
				}
				return protocol.ServerHello{Version: protocol.Version, Codec: negotiated}
			})
			if err != nil {
				return
			}
			_ = res
			sess := transport.NewStreamSession(conn)
			defer sess.Close()

			// Connection 1 focuses page-b; reconnections initially report page-a so we verify restore.
			focused := "page-b"
			if n > 1 {
				focused = "page-a"
			}
			_ = sess.SendControl(connCtx, protocol.ControlMessage{
				Type:           protocol.MessageTypeWorkspaceState,
				WorkspaceState: &protocol.WorkspaceState{FocusedPageID: focused, Pages: pages},
			})
			_ = sess.SendControl(connCtx, protocol.ControlMessage{
				Type: protocol.MessageTypeSessionStatus,
				SessionStatus: &protocol.SessionStatus{
					Codec:        negotiated,
					Encoder:      negotiated,
					CDPProxyAddr: "127.0.0.1:9222",
				},
			})

			if negotiated == string(media.CodecRaw) {
				color := makeSolidBlueRGBA(64, 48)
				if n > 1 {
					color = makeSolidGreenRGBA(64, 48)
				}
				_ = sendRawColorFrame(connCtx, sess, color)
			}

			for {
				msg, err := sess.RecvControl(connCtx)
				if err != nil {
					return
				}
				if msg.Type == protocol.MessageTypeTab && msg.Tab != nil && msg.Tab.Action == protocol.TabSelect {
					select {
					case selectedPageCh <- msg.Tab.PageID:
					default:
					}
					_ = sess.SendControl(connCtx, protocol.ControlMessage{
						Type:           protocol.MessageTypeWorkspaceState,
						WorkspaceState: &protocol.WorkspaceState{FocusedPageID: msg.Tab.PageID, Pages: pages},
					})
					if negotiated == string(media.CodecRaw) && n > 1 {
						_ = sendRawColorFrame(connCtx, sess, makeSolidGreenRGBA(64, 48))
					}
				}
				if msg.Type == protocol.MessageTypeRequestKeyFrame && negotiated == string(media.CodecRaw) && n > 1 {
					_ = sendRawColorFrame(connCtx, sess, makeSolidGreenRGBA(64, 48))
				}
			}
		})
	}()
	t.Cleanup(func() { srvCancel(); <-srvDone })
	waitIPCReady(t, ipc.Ready(), srvDone)

	inR, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
	out := &syncBuffer{}

	runCtx, runCancel := context.WithCancel(ctx)
	t.Cleanup(runCancel)
	client := attach.NewClient(attach.Config{
		SocketPath:  sockPath,
		ConfigPath:  cfgPath,
		Preferences: config.Defaults(),
		Stdin:       inR,
		Stdout:      out,
		WinSize:     newFakeWinSizeSource(term.WinSize{Cols: 80, Rows: 24, WidthPx: 800, HeightPx: 480}),
		// Large backoff proves settings-triggered reconnect bypasses backoff completely.
		Reconnect: attach.ReconnectPolicy{
			InitialDelay: 10 * time.Second,
			MaxDelay:     10 * time.Second,
			TickInterval: 1 * time.Second,
		},
	})
	t.Cleanup(func() { _ = client.Close() })

	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(runCtx) }()

	if got := waitStringChan(t, helloCodecCh); got != string(media.CodecRaw) {
		t.Fatalf("initial negotiated codec = %q, want raw", got)
	}
	waitForMatchingKittyBlueFrame(t, out)

	openOff := out.Len()
	_, _ = io.WriteString(inW, "\x1b[44;5u")
	waitForOutputAfter(t, outputExpect{
		out:    out,
		offset: openOff,
		wants:  []string{"Preferred Codec", "‹ auto › (raw)"},
	})

	// Navigate down 4 times (Zoom -> DPR -> Quality -> Graphics -> Preferred Codec).
	// Stepping auto -> raw in local mode keeps effective codec unchanged: persists without reconnecting.
	rawStepOff := out.Len()
	_, _ = io.WriteString(inW, "jjjj\x1b[C")
	waitForOutputAfter(t, outputExpect{
		out:    out,
		offset: rawStepOff,
		wants:  []string{"‹ raw ›", "Saved"},
	})
	assertSavedCodec(t, cfgPath, string(media.CodecRaw))
	time.Sleep(120 * time.Millisecond)
	if got := connNum.Load(); got != 1 {
		t.Fatalf("connNum after auto->raw local no-op = %d, want 1", got)
	}

	// Step raw -> h264: must trigger immediate zero-backoff reconnect, restore page-b, and update status.
	h264Off := out.Len()
	start := time.Now()
	_, _ = io.WriteString(inW, "\x1b[C")
	if got := waitStringChan(t, helloCodecCh); got != string(media.CodecH264) {
		t.Fatalf("reconnected codec = %q, want h264", got)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("settings codec reconnect took %s, want immediate zero-backoff (<3s)", elapsed)
	}
	if restored := waitStringChan(t, selectedPageCh); restored != "page-b" {
		t.Fatalf("restored Focused Page = %q, want page-b", restored)
	}
	waitForOutputAfter(t, outputExpect{
		out:    out,
		offset: h264Off,
		wants:  []string{"‹ h264 ›", "h264"},
	})
	if strings.Contains(out.String()[h264Off:], "Reconnecting in") {
		t.Fatalf("settings-triggered reconnect unexpectedly showed backoff prompt:\n%s", out.String()[h264Off:])
	}
	assertSavedCodec(t, cfgPath, string(media.CodecH264))

	// Click › on Preferred Codec stepper to switch h264 -> vp8.
	codecRow, codecStart := locateModalText(out.String()[h264Off:], "‹ h264 ›")
	if codecRow == 0 || codecStart == 0 {
		t.Fatal("could not locate ‹ h264 › codec stepper")
	}
	vp8Off := out.Len()
	_, _ = io.WriteString(inW, fmt.Sprintf("\x1b[<0;%d;%dM\x1b[<0;%d;%dm", codecStart+7, codecRow, codecStart+7, codecRow))
	if got := waitStringChan(t, helloCodecCh); got != string(media.CodecVP8) {
		t.Fatalf("reconnected codec after click › = %q, want vp8", got)
	}
	if restored := waitStringChan(t, selectedPageCh); restored != "page-b" {
		t.Fatalf("restored Focused Page after vp8 = %q, want page-b", restored)
	}
	waitForOutputAfter(t, outputExpect{out: out, offset: vp8Off, wants: []string{"‹ vp8 ›", "vp8"}})
	assertSavedCodec(t, cfgPath, string(media.CodecVP8))

	// Press '0' to reset Preferred Codec vp8 -> auto (effective raw locally) and immediately reconnect back to raw.
	autoOff := out.Len()
	_, _ = io.WriteString(inW, "0")
	if got := waitStringChan(t, helloCodecCh); got != string(media.CodecRaw) {
		t.Fatalf("reconnected codec after reset to auto = %q, want raw", got)
	}
	if restored := waitStringChan(t, selectedPageCh); restored != "page-b" {
		t.Fatalf("restored Focused Page after reset to auto = %q, want page-b", restored)
	}
	waitForOutputAfter(t, outputExpect{out: out, offset: autoOff, wants: []string{"‹ auto › (raw)"}})
	assertSavedCodec(t, cfgPath, config.Auto)

	// Close modal via Esc: cached green frame from reconnected raw session renders immediately.
	_, _ = io.WriteString(inW, "\x1b[27u")
	waitForMatchingKittyGreenFrame(t, out)

	runCancel()
	waitForRunExit(t, runDone, "context cancel")
}

func assertSavedCodec(t *testing.T, cfgPath, want string) {
	t.Helper()
	loaded, warnings := config.Load(cfgPath)
	if len(warnings) > 0 {
		t.Fatalf("config.Load(%s) warnings = %v", cfgPath, warnings)
	}
	if loaded.Codec != want {
		t.Fatalf("saved config Codec = %q, want %q", loaded.Codec, want)
	}
}

func assertSavedQUIC(t *testing.T, cfgPath string, want bool) {
	t.Helper()
	loaded, warnings := config.Load(cfgPath)
	if len(warnings) > 0 {
		t.Fatalf("config.Load(%s) warnings = %v", cfgPath, warnings)
	}
	if loaded.QUIC != want {
		t.Fatalf("saved config QUIC = %v, want %v", loaded.QUIC, want)
	}
}

func TestAttachSettingsModalQUICLocalPersistsWithoutReconnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "s.sock")
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	var connNum atomic.Int32

	ipc := serve.NewIPCServer(sockPath)
	srvCtx, srvCancel := context.WithCancel(ctx)
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- ipc.Serve(srvCtx, func(connCtx context.Context, conn net.Conn) {
			connNum.Add(1)
			if _, err := transport.ServerHandshake(connCtx, conn, func(ch protocol.ClientHello) protocol.ServerHello {
				return protocol.ServerHello{Version: protocol.Version, Codec: string(media.CodecRaw)}
			}); err != nil {
				return
			}
			sess := transport.NewStreamSession(conn)
			defer sess.Close()
			_ = sess.SendControl(connCtx, protocol.ControlMessage{
				Type: protocol.MessageTypeWorkspaceState,
				WorkspaceState: &protocol.WorkspaceState{
					FocusedPageID: "u1",
					Pages:         []protocol.PageSummary{{PageID: "u1", Space: protocol.UserSpace, Kind: protocol.WorkspaceUser, Title: "Local", URL: "https://local.test"}},
				},
			})
			_ = sendRawColorFrame(connCtx, sess, makeSolidBlueRGBA(64, 48))
			<-connCtx.Done()
		})
	}()
	t.Cleanup(func() { srvCancel(); <-srvDone })
	waitIPCReady(t, ipc.Ready(), srvDone)

	inR, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
	out := &syncBuffer{}

	runCtx, runCancel := context.WithCancel(ctx)
	t.Cleanup(runCancel)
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
		wants:  []string{"QUIC Acceleration", "[ on ] (remote only)"},
	})

	// Navigate down 5 times to QUIC Acceleration and toggle off via Enter.
	offOut := out.Len()
	_, _ = io.WriteString(inW, "jjjjj\r")
	waitForOutputAfter(t, outputExpect{
		out:    out,
		offset: offOut,
		wants:  []string{"[ off ] (remote only)", "Saved"},
	})
	assertSavedQUIC(t, cfgPath, false)
	time.Sleep(120 * time.Millisecond)
	if got := connNum.Load(); got != 1 {
		t.Fatalf("local QUIC toggle off reconnected: connNum = %d, want 1", got)
	}

	// Toggle back on via Space.
	onOut := out.Len()
	_, _ = io.WriteString(inW, " ")
	waitForOutputAfter(t, outputExpect{
		out:    out,
		offset: onOut,
		wants:  []string{"[ on ] (remote only)", "Saved"},
	})
	assertSavedQUIC(t, cfgPath, true)
	if got := connNum.Load(); got != 1 {
		t.Fatalf("local QUIC toggle on reconnected: connNum = %d, want 1", got)
	}

	runCancel()
	waitForRunExit(t, runDone, "context cancel")
}

func TestAttachSettingsModalQUICRemoteToggleReconnectsBetweenQUICAndSSH(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess build test in short mode")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()

	env := newAttachTestEnv(t, ctx)
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	helloQUICCh := make(chan bool, 8)

	startAttachQUICDaemon(t, ctx, serve.DaemonConfig{
		SocketPath: env.sockPath,
		QUICAddr:   "127.0.0.1:0",
		OnSession: func(sessCtx context.Context, vs *serve.ViewingSession) error {
			select {
			case helloQUICCh <- vs.ClientHello.QUIC:
			case <-sessCtx.Done():
			}
			_ = vs.Session.SendControl(sessCtx, protocol.ControlMessage{
				Type: protocol.MessageTypeWorkspaceState,
				WorkspaceState: &protocol.WorkspaceState{
					FocusedPageID: "u1",
					Pages:         []protocol.PageSummary{{PageID: "u1", Space: protocol.UserSpace, Kind: protocol.WorkspaceUser, Title: "Remote", URL: "https://remote.test"}},
				},
			})
			_ = vs.Session.SendControl(sessCtx, protocol.ControlMessage{
				Type: protocol.MessageTypeSessionStatus,
				SessionStatus: &protocol.SessionStatus{
					Codec:        vs.ServerHello.Codec,
					Encoder:      vs.ServerHello.Codec,
					CDPProxyAddr: "127.0.0.1:9222",
				},
			})
			_ = sendRawColorFrame(sessCtx, vs.Session, makeSolidBlueRGBA(64, 48))
			<-sessCtx.Done()
			return nil
		},
	})

	inR, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
	out := &syncBuffer{}

	runCtx, runCancel := context.WithCancel(ctx)
	t.Cleanup(runCancel)
	client := attach.NewClient(attach.Config{
		Host:            "devbox",
		SSHBin:          env.sshHelper,
		RemoteBin:       env.binPath,
		SocketPath:      env.sockPath,
		ConfigPath:      cfgPath,
		Preferences:     config.Defaults(),
		Codec:           media.CodecRaw,
		QUICDialTimeout: 2 * time.Second,
		Stdin:           inR,
		Stdout:          out,
		WinSize:         newFakeWinSizeSource(term.WinSize{Cols: 80, Rows: 24, WidthPx: 800, HeightPx: 480}),
		Reconnect: attach.ReconnectPolicy{
			InitialDelay: 10 * time.Second,
			MaxDelay:     10 * time.Second,
		},
	})
	t.Cleanup(func() { _ = client.Close() })

	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(runCtx) }()

	if got := waitBoolChan(t, helloQUICCh); !got {
		t.Fatal("initial ClientHello.QUIC = false, want true")
	}
	waitForMatchingKittyBlueFrame(t, out)

	openOff := out.Len()
	_, _ = io.WriteString(inW, "\x1b[44;5u")
	waitForOutputAfter(t, outputExpect{
		out:    out,
		offset: openOff,
		wants:  []string{"QUIC (devbox)", "QUIC Acceleration", "[ on ]"},
	})

	// Click [ on ] to toggle QUIC off: must immediately reconnect without QUIC and display SSH (devbox).
	qRow, qCol := locateModalText(out.String()[openOff:], "[ on ]")
	if qRow == 0 || qCol == 0 {
		t.Fatal("could not locate [ on ] toggle in Settings Modal")
	}
	offStart := time.Now()
	offOut := out.Len()
	_, _ = io.WriteString(inW, fmt.Sprintf("\x1b[<0;%d;%dM\x1b[<0;%d;%dm", qCol+2, qRow, qCol+2, qRow))
	if got := waitBoolChan(t, helloQUICCh); got {
		t.Fatal("reconnected ClientHello.QUIC after toggle off = true, want false")
	}
	if elapsed := time.Since(offStart); elapsed > 4*time.Second {
		t.Fatalf("QUIC toggle off reconnect took %s, want immediate zero-backoff", elapsed)
	}
	waitForOutputAfter(t, outputExpect{
		out:    out,
		offset: offOut,
		wants:  []string{"SSH (devbox)", "[ off ]"},
	})
	assertSavedQUIC(t, cfgPath, false)
	time.Sleep(250 * time.Millisecond)
	if strings.Contains(out.String()[offOut:], "QUIC (devbox)") {
		t.Fatalf("unexpected QUIC upgrade while QUIC disabled:\n%s", out.String()[offOut:])
	}

	// Toggle QUIC back on via Enter: must immediately reconnect with QUIC=true and upgrade live to QUIC (devbox).
	onOut := out.Len()
	_, _ = io.WriteString(inW, "\r")
	if got := waitBoolChan(t, helloQUICCh); !got {
		t.Fatal("reconnected ClientHello.QUIC after toggle on = false, want true")
	}
	waitForOutputAfter(t, outputExpect{
		out:    out,
		offset: onOut,
		wants:  []string{"QUIC (devbox)", "[ on ]"},
	})
	assertSavedQUIC(t, cfgPath, true)

	runCancel()
	waitForRunExit(t, runDone, "context cancel")
}

func waitBoolChan(t *testing.T, ch <-chan bool) bool {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for bool value")
		return false
	}
}

func TestAttachSettingsModalResetToDefaultsHotOnlyWithoutUnnecessaryReconnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "s.sock")
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	ctrlCh := make(chan protocol.ControlMessage, 32)
	var connNum atomic.Int32

	ipc := serve.NewIPCServer(sockPath)
	srvCtx, srvCancel := context.WithCancel(ctx)
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- ipc.Serve(srvCtx, func(connCtx context.Context, conn net.Conn) {
			connNum.Add(1)
			if _, err := transport.ServerHandshake(connCtx, conn, func(ch protocol.ClientHello) protocol.ServerHello {
				return protocol.ServerHello{Version: protocol.Version, Codec: string(media.CodecRaw)}
			}); err != nil {
				return
			}
			sess := transport.NewStreamSession(conn)
			defer sess.Close()
			_ = sess.SendControl(connCtx, protocol.ControlMessage{
				Type: protocol.MessageTypeWorkspaceState,
				WorkspaceState: &protocol.WorkspaceState{
					FocusedPageID: "u1",
					Pages:         []protocol.PageSummary{{PageID: "u1", Space: protocol.UserSpace, Kind: protocol.WorkspaceUser, Title: "ResetHot", URL: "https://hot.test"}},
				},
			})
			_ = sendRawColorFrame(connCtx, sess, makeSolidBlueRGBA(64, 48))
			for {
				msg, err := sess.RecvControl(connCtx)
				if err != nil {
					return
				}
				select {
				case ctrlCh <- msg:
				default:
				}
			}
		})
	}()
	t.Cleanup(func() { srvCancel(); <-srvDone })
	waitIPCReady(t, ipc.Ready(), srvDone)

	prefs := config.ViewerConfig{
		Version:      config.CurrentVersion,
		DPR:          "2",
		Codec:        config.Auto,
		Quality:      config.QualityHigh,
		QUIC:         false,
		GraphicsMode: config.GraphicsModeInline,
	}
	if err := config.Save(cfgPath, prefs); err != nil {
		t.Fatalf("config.Save() error = %v", err)
	}

	inR, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
	out := &syncBuffer{}
	go func() {
		_, _ = io.WriteString(inW, "\x1b_Gi=31;ENOENT\x1b\\\x1b_Gi=32;OK\x1b\\")
	}()

	runCtx, runCancel := context.WithCancel(ctx)
	t.Cleanup(runCancel)
	client := attach.NewClient(attach.Config{
		SocketPath:   sockPath,
		ConfigPath:   cfgPath,
		Preferences:  prefs,
		DPR:          2,
		Quality:      config.QualityHigh,
		DisableQUIC:  true,
		GraphicsMode: term.GraphicsModeInline,
		Stdin:        inR,
		Stdout:       out,
		WinSize:      newFakeWinSizeSource(term.WinSize{Cols: 80, Rows: 24, WidthPx: 800, HeightPx: 480}),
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
		wants:  []string{"‹ 2 ›", "‹ high ›", "‹ inline ›", "[ off ] (remote only)", "Reset to Defaults"},
	})

	// Wrap up with k to land on Reset to Defaults and activate via Enter.
	resetOff := out.Len()
	_, _ = io.WriteString(inW, "k\r")
	msg := waitForControlMessage(t, ctrlCh, protocol.MessageTypeResize)
	wantVP := protocol.Viewport{Width: 800, Height: 440, DeviceScaleFactor: 1}
	if msg.Resize == nil || *msg.Resize != wantVP {
		t.Fatalf("resize after reset = %+v, want %+v", msg.Resize, wantVP)
	}
	waitForOutputAfter(t, outputExpect{
		out:    out,
		offset: resetOff,
		wants:  []string{"‹ auto › (1x)", "‹ auto › (raw: uncompressed)", "‹ auto › (file)", "[ on ] (remote only)", "Defaults restored"},
	})

	loaded, warnings := config.Load(cfgPath)
	if len(warnings) > 0 || loaded != config.Defaults() {
		t.Fatalf("reset config = (%+v, warnings=%v), want %+v", loaded, warnings, config.Defaults())
	}
	time.Sleep(120 * time.Millisecond)
	if got := connNum.Load(); got != 1 {
		t.Fatalf("hot-only local reset reconnected: connNum = %d, want 1", got)
	}

	// Closing modal must render cached frame with restored probed file mode (t=f).
	closeOff := out.Len()
	_, _ = io.WriteString(inW, "\x1b[27u")
	waitForOutputAfter(t, outputExpect{out: out, offset: closeOff, wants: []string{"\x1b_Ga=T,", ",t=f,"}})

	runCancel()
	waitForRunExit(t, runDone, "context cancel")
}

func TestAttachSettingsModalResetToDefaultsReconnectsWhenCodecOrRemoteQUICChanged(t *testing.T) {
	t.Run("LocalCodecChanged", func(t *testing.T) {
		if _, err := media.DiscoverFFmpeg(); err != nil {
			t.Skipf("ffmpeg unavailable: %v", err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()

		sockPath := filepath.Join(t.TempDir(), "s.sock")
		cfgPath := filepath.Join(t.TempDir(), "config.json")
		helloCh := make(chan protocol.ClientHello, 4)

		ipc := serve.NewIPCServer(sockPath)
		srvCtx, srvCancel := context.WithCancel(ctx)
		srvDone := make(chan error, 1)
		go func() {
			srvDone <- ipc.Serve(srvCtx, func(connCtx context.Context, conn net.Conn) {
				var negotiated string
				if _, err := transport.ServerHandshake(connCtx, conn, func(ch protocol.ClientHello) protocol.ServerHello {
					negotiated = string(media.NegotiateCodec(ch.Codecs, media.CodecRaw))
					select {
					case helloCh <- ch:
					case <-connCtx.Done():
					}
					return protocol.ServerHello{Version: protocol.Version, Codec: negotiated}
				}); err != nil {
					return
				}
				sess := transport.NewStreamSession(conn)
				defer sess.Close()
				_ = sess.SendControl(connCtx, protocol.ControlMessage{
					Type: protocol.MessageTypeWorkspaceState,
					WorkspaceState: &protocol.WorkspaceState{
						FocusedPageID: "u1",
						Pages:         []protocol.PageSummary{{PageID: "u1", Space: protocol.UserSpace, Kind: protocol.WorkspaceUser, Title: "CodecReset", URL: "https://c.test"}},
					},
				})
				_ = sess.SendControl(connCtx, protocol.ControlMessage{
					Type: protocol.MessageTypeSessionStatus,
					SessionStatus: &protocol.SessionStatus{
						Codec:   negotiated,
						Encoder: negotiated,
					},
				})
				<-connCtx.Done()
			})
		}()
		t.Cleanup(func() { srvCancel(); <-srvDone })
		waitIPCReady(t, ipc.Ready(), srvDone)

		prefs := config.ViewerConfig{
			Version:      config.CurrentVersion,
			DPR:          "2",
			Codec:        string(media.CodecVP8),
			Quality:      config.QualityHigh,
			QUIC:         false,
			GraphicsMode: config.GraphicsModeInline,
		}
		if err := config.Save(cfgPath, prefs); err != nil {
			t.Fatalf("config.Save() error = %v", err)
		}

		inR, inW := io.Pipe()
		t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
		out := &syncBuffer{}

		runCtx, runCancel := context.WithCancel(ctx)
		t.Cleanup(runCancel)
		client := attach.NewClient(attach.Config{
			SocketPath:  sockPath,
			ConfigPath:  cfgPath,
			Preferences: prefs,
			DPR:         2,
			Codec:       media.CodecVP8,
			Quality:     config.QualityHigh,
			DisableQUIC: true,
			Stdin:       inR,
			Stdout:      out,
			WinSize:     newFakeWinSizeSource(term.WinSize{Cols: 80, Rows: 24, WidthPx: 800, HeightPx: 480}),
			Reconnect: attach.ReconnectPolicy{
				InitialDelay: 10 * time.Second,
				MaxDelay:     10 * time.Second,
			},
		})
		t.Cleanup(func() { _ = client.Close() })

		runDone := make(chan error, 1)
		go func() { runDone <- client.Run(runCtx) }()

		firstHello := waitHelloChan(t, helloCh)
		if len(firstHello.Codecs) == 0 || firstHello.Codecs[0] != string(media.CodecVP8) {
			t.Fatalf("initial ClientHello.Codecs = %v, want vp8 first", firstHello.Codecs)
		}
		waitForOutputContains(t, out, "CodecReset", "⚙")

		openOff := out.Len()
		_, _ = io.WriteString(inW, "\x1b[44;5u")
		waitForOutputAfter(t, outputExpect{out: out, offset: openOff, wants: []string{"‹ vp8 ›", "Reset to Defaults"}})

		resetRow, resetCol := locateModalText(out.String()[openOff:], "Reset to Defaults")
		if resetRow == 0 || resetCol == 0 {
			t.Fatal("could not locate Reset to Defaults row")
		}
		resetOff := out.Len()
		_, _ = io.WriteString(inW, fmt.Sprintf("\x1b[<0;%d;%dM\x1b[<0;%d;%dm", resetCol+2, resetRow, resetCol+2, resetRow))

		secondHello := waitHelloChan(t, helloCh)
		if len(secondHello.Codecs) == 0 || secondHello.Codecs[0] != string(media.CodecRaw) {
			t.Fatalf("reset ClientHello.Codecs = %v, want raw first", secondHello.Codecs)
		}
		if secondHello.Quality != config.QualityAuto {
			t.Fatalf("reset ClientHello.Quality = %q, want auto", secondHello.Quality)
		}
		if secondHello.Viewport != (protocol.Viewport{Width: 800, Height: 440, DeviceScaleFactor: 1}) {
			t.Fatalf("reset ClientHello.Viewport = %+v, want 800x440@1x", secondHello.Viewport)
		}
		waitForOutputAfter(t, outputExpect{
			out:    out,
			offset: resetOff,
			wants:  []string{"‹ auto › (raw)", "‹ auto › (raw: uncompressed)", "Defaults restored"},
		})
		loaded, warnings := config.Load(cfgPath)
		if len(warnings) > 0 || loaded != config.Defaults() {
			t.Fatalf("reset config = (%+v, warnings=%v), want %+v", loaded, warnings, config.Defaults())
		}

		runCancel()
		waitForRunExit(t, runDone, "context cancel")
	})

	t.Run("RemoteQUICChanged", func(t *testing.T) {
		if testing.Short() {
			t.Skip("skipping subprocess build test in short mode")
		}
		if _, err := media.DiscoverFFmpeg(); err != nil {
			t.Skipf("ffmpeg unavailable: %v", err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
		defer cancel()

		env := newAttachTestEnv(t, ctx)
		cfgPath := filepath.Join(t.TempDir(), "config.json")
		helloQUICCh := make(chan bool, 4)

		startAttachQUICDaemon(t, ctx, serve.DaemonConfig{
			SocketPath: env.sockPath,
			QUICAddr:   "127.0.0.1:0",
			OnSession: func(sessCtx context.Context, vs *serve.ViewingSession) error {
				select {
				case helloQUICCh <- vs.ClientHello.QUIC:
				case <-sessCtx.Done():
				}
				_ = vs.Session.SendControl(sessCtx, protocol.ControlMessage{
					Type: protocol.MessageTypeWorkspaceState,
					WorkspaceState: &protocol.WorkspaceState{
						FocusedPageID: "u1",
						Pages:         []protocol.PageSummary{{PageID: "u1", Space: protocol.UserSpace, Kind: protocol.WorkspaceUser, Title: "RemoteReset", URL: "https://r.test"}},
					},
				})
				_ = vs.Session.SendControl(sessCtx, protocol.ControlMessage{
					Type: protocol.MessageTypeSessionStatus,
					SessionStatus: &protocol.SessionStatus{
						Codec:   vs.ServerHello.Codec,
						Encoder: vs.ServerHello.Codec,
					},
				})
				<-sessCtx.Done()
				return nil
			},
		})

		prefs := config.Defaults()
		prefs.QUIC = false
		if err := config.Save(cfgPath, prefs); err != nil {
			t.Fatalf("config.Save() error = %v", err)
		}

		inR, inW := io.Pipe()
		t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
		out := &syncBuffer{}

		runCtx, runCancel := context.WithCancel(ctx)
		t.Cleanup(runCancel)
		client := attach.NewClient(attach.Config{
			Host:            "devbox",
			SSHBin:          env.sshHelper,
			RemoteBin:       env.binPath,
			SocketPath:      env.sockPath,
			ConfigPath:      cfgPath,
			Preferences:     prefs,
			DisableQUIC:     true,
			QUICDialTimeout: 2 * time.Second,
			Stdin:           inR,
			Stdout:          out,
			WinSize:         newFakeWinSizeSource(term.WinSize{Cols: 80, Rows: 24, WidthPx: 800, HeightPx: 480}),
			Reconnect: attach.ReconnectPolicy{
				InitialDelay: 10 * time.Second,
				MaxDelay:     10 * time.Second,
			},
		})
		t.Cleanup(func() { _ = client.Close() })

		runDone := make(chan error, 1)
		go func() { runDone <- client.Run(runCtx) }()

		if got := waitBoolChan(t, helloQUICCh); got {
			t.Fatal("initial ClientHello.QUIC = true, want false")
		}
		waitForOutputContains(t, out, "RemoteReset", "⚙")

		openOff := out.Len()
		_, _ = io.WriteString(inW, "\x1b[44;5u")
		waitForOutputAfter(t, outputExpect{out: out, offset: openOff, wants: []string{"SSH (devbox)", "[ off ]", "Reset to Defaults"}})

		// Wrap up to Reset to Defaults with k and activate via Space.
		resetOff := out.Len()
		_, _ = io.WriteString(inW, "k ")
		if got := waitBoolChan(t, helloQUICCh); !got {
			t.Fatal("reset ClientHello.QUIC = false, want true")
		}
		waitForOutputAfter(t, outputExpect{
			out:    out,
			offset: resetOff,
			wants:  []string{"QUIC (devbox)", "[ on ]", "Defaults restored"},
		})
		loaded, warnings := config.Load(cfgPath)
		if len(warnings) > 0 || loaded != config.Defaults() {
			t.Fatalf("reset config = (%+v, warnings=%v), want %+v", loaded, warnings, config.Defaults())
		}

		runCancel()
		waitForRunExit(t, runDone, "context cancel")
	})
}

func waitHelloChan(t *testing.T, ch <-chan protocol.ClientHello) protocol.ClientHello {
	t.Helper()
	select {
	case h := <-ch:
		return h
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ClientHello")
		return protocol.ClientHello{}
	}
}
