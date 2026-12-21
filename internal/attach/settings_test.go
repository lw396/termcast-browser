package attach_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/lw396/termcast-browser/internal/attach"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/serve"
	"github.com/lw396/termcast-browser/internal/term"
	"github.com/lw396/termcast-browser/internal/transport"
	"github.com/quic-go/quic-go"
)

func TestAttachSettingsModalToggleClearRestoreAndZeroLeak(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "settings.sock")
	sendGreenCh := make(chan struct{}, 1)
	ctrlCh := make(chan protocol.ControlMessage, 32)
	startSettingsTestDaemon(t, ctx, sockPath, sendGreenCh, ctrlCh)

	inR, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
	out := &syncBuffer{}

	runCtx, runCancel := context.WithCancel(ctx)
	client := attach.NewClient(attach.Config{
		SocketPath: sockPath,
		DPR:        2,
		Stdin:      inR,
		Stdout:     out,
		WinSize:    newFakeWinSizeSource(term.WinSize{Cols: 80, Rows: 24, WidthPx: 800, HeightPx: 480}),
	})
	t.Cleanup(func() { _ = client.Close() })

	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(runCtx) }()

	waitForMatchingKittyBlueFrame(t, out)
	waitForOutputContains(t, out, "Docs", "⚙")

	// Open modal via Top Bar ⚙ click (col 79, row 2).
	openOffset := out.Len()
	_, _ = io.WriteString(inW, "\x1b[<0;79;2M\x1b[<0;79;2m")
	waitForOutputAfter(t, outputExpect{
		out:    out,
		offset: openOffset,
		wants:  []string{"\x1b_Ga=d,", "Settings", "LOCAL", "local", "raw", "800×440", "400×220", "2x", "inline", "User Space"},
	})

	// Send new green frame + keys + paste + inside-card click + Top Bar Back click while modal is open.
	afterOpen := out.Len()
	sendGreenCh <- struct{}{}
	_, _ = io.WriteString(inW, "abc\x1b[200~leaked-paste\x1b[201~\x1b[<0;40;12M\x1b[<0;40;12m\x1b[<0;2;2M\x1b[<0;2;2m")
	time.Sleep(150 * time.Millisecond)

	if strings.Contains(out.String()[afterOpen:], "\x1b_Ga=T,") {
		t.Fatal("rendered a Kitty Graphics video frame while Settings Modal was open")
	}
	assertNoControlMessages(t, ctrlCh, "while Settings Modal open")

	// Close modal by clicking outside the card backdrop (col 1, row 3): cached green frame must render immediately.
	_, _ = io.WriteString(inW, "\x1b[<0;1;3M\x1b[<0;1;3m")
	waitForMatchingKittyGreenFrame(t, out)
	assertNoControlMessages(t, ctrlCh, "after closing Settings Modal (must not send resize)")

	// Open via Ctrl+, and close via Escape.
	ctrlCommaOff := out.Len()
	_, _ = io.WriteString(inW, "\x1b[44;5u")
	waitForOutputAfter(t, outputExpect{out: out, offset: ctrlCommaOff, wants: []string{"\x1b_Ga=d,", "Settings"}})

	escCloseOff := out.Len()
	_, _ = io.WriteString(inW, "\x1b[27u")
	waitForOutputAfter(t, outputExpect{out: out, offset: escCloseOff, wants: []string{"\x1b_Ga=T,"}})

	// Open via Ctrl+, and close via Ctrl+,.
	toggleOff := out.Len()
	_, _ = io.WriteString(inW, "\x1b[44;5u")
	waitForOutputAfter(t, outputExpect{out: out, offset: toggleOff, wants: []string{"Settings"}})
	toggleCloseOff := out.Len()
	_, _ = io.WriteString(inW, "\x1b[44;5u")
	waitForOutputAfter(t, outputExpect{out: out, offset: toggleCloseOff, wants: []string{"\x1b_Ga=T,"}})

	// Click ⚙ while editing address bar: cancels address editing and opens Settings Modal cleanly.
	_, _ = io.WriteString(inW, "\x1b[108;6udraft-url")
	time.Sleep(60 * time.Millisecond)
	editOpenOff := out.Len()
	// In edit mode at width 80, ⚙ is at cols 72..74 (left of Esc at cols 76..80).
	_, _ = io.WriteString(inW, "\x1b[<0;73;2M\x1b[<0;73;2m")
	waitForOutputAfter(t, outputExpect{out: out, offset: editOpenOff, wants: []string{"\x1b_Ga=d,", "Settings"}})

	// Close via clicking ⚙ again (back in browse/settings right-aligned slot col 79).
	gearCloseOff := out.Len()
	_, _ = io.WriteString(inW, "\x1b[<0;79;2M\x1b[<0;79;2m")
	waitForOutputAfter(t, outputExpect{out: out, offset: gearCloseOff, wants: []string{"\x1b_Ga=T,"}})

	// Open via Ctrl+, and close by clicking the modal [×] button without leaking MouseUp.
	xOpenOff := out.Len()
	_, _ = io.WriteString(inW, "\x1b[44;5u")
	waitForOutputAfter(t, outputExpect{out: out, offset: xOpenOff, wants: []string{"[×]"}})
	xRow, xCol := locateModalText(out.String()[xOpenOff:], "[×]")
	if xRow == 0 || xCol == 0 {
		t.Fatal("could not locate [×] button in rendered Settings Modal")
	}
	xCloseOff := out.Len()
	_, _ = io.WriteString(inW, fmt.Sprintf("\x1b[<0;%d;%dM\x1b[<0;%d;%dm", xCol+1, xRow, xCol+1, xRow))
	waitForOutputAfter(t, outputExpect{out: out, offset: xCloseOff, wants: []string{"\x1b_Ga=T,"}})
	assertNoControlMessages(t, ctrlCh, "after all modal open/close cycles")

	runCancel()
	waitForRunExit(t, runDone, "context cancel")
}

func TestAttachSettingsModalLiveQUICUpgradeUpdatesTransportStatus(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess build test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	env := newAttachTestEnv(t, ctx)
	releaseQUIC := make(chan struct{})
	startGatedQUICDaemon(t, ctx, env.sockPath, releaseQUIC)

	inR, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
	out := &syncBuffer{}

	runCtx, runCancel := context.WithCancel(ctx)
	client := attach.NewClient(attach.Config{
		Host:            "devbox",
		SSHBin:          env.sshHelper,
		RemoteBin:       env.binPath,
		SocketPath:      env.sockPath,
		Codec:           media.CodecRaw,
		QUICDialTimeout: 5 * time.Second,
		Stdin:           inR,
		Stdout:          out,
		WinSize:         newFakeWinSizeSource(term.WinSize{Cols: 80, Rows: 24, WidthPx: 640, HeightPx: 480}),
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
		wants:  []string{"Settings", "SSH (devbox)"},
	})

	// Commit QUIC upgrade while modal is already open; Transport row must refresh live to QUIC.
	upgradeOff := out.Len()
	close(releaseQUIC)
	waitForOutputAfter(t, outputExpect{
		out:    out,
		offset: upgradeOff,
		wants:  []string{"QUIC (devbox)"},
	})

	runCancel()
	waitForRunExit(t, runDone, "context cancel")
}

func TestAttachSettingsModalResizeReflowAndDisconnectAutoClose(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "settings-resize.sock")
	dropFirstCh := make(chan struct{})
	var connNum atomic.Int32

	ipc := serve.NewIPCServer(sockPath)
	srvCtx, srvCancel := context.WithCancel(ctx)
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- ipc.Serve(srvCtx, func(connCtx context.Context, conn net.Conn) {
			n := connNum.Add(1)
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
					FocusedPageID: "p1",
					Pages:         []protocol.PageSummary{{PageID: "p1", Kind: protocol.WorkspaceUser, Title: "Main", URL: "https://main.test"}},
				},
			})
			if n == 1 {
				_ = sendRawColorFrame(connCtx, sess, makeSolidBlueRGBA(64, 48))
				select {
				case <-dropFirstCh:
				case <-connCtx.Done():
				}
				return
			}
			_ = sendRawColorFrame(connCtx, sess, makeSolidGreenRGBA(64, 48))
			<-connCtx.Done()
		})
	}()
	t.Cleanup(func() { srvCancel(); <-srvDone })
	<-ipc.Ready()

	inR, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
	out := &syncBuffer{}
	winSrc := newFakeWinSizeSource(term.WinSize{Cols: 80, Rows: 24, WidthPx: 800, HeightPx: 480})

	runCtx, runCancel := context.WithCancel(ctx)
	client := attach.NewClient(attach.Config{
		SocketPath: sockPath,
		Stdin:      inR,
		Stdout:     out,
		WinSize:    winSrc,
		Reconnect: attach.ReconnectPolicy{
			InitialDelay: 40 * time.Millisecond,
			MaxDelay:     120 * time.Millisecond,
			TickInterval: 20 * time.Millisecond,
		},
	})
	t.Cleanup(func() { _ = client.Close() })

	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(runCtx) }()

	waitForMatchingKittyBlueFrame(t, out)
	openOff := out.Len()
	_, _ = io.WriteString(inW, "\x1b[44;5u")
	waitForOutputAfter(t, outputExpect{out: out, offset: openOff, wants: []string{"Settings", "LOCAL"}})

	// Narrow terminal resize while modal is open must reflow cleanly within 32 cols without corrupting rows 1-2.
	resizeOff := out.Len()
	winSrc.push(term.WinSize{Cols: 32, Rows: 12, WidthPx: 320, HeightPx: 240})
	waitForOutputAfter(t, outputExpect{out: out, offset: resizeOff, wants: []string{"\x1b[12;1H", "Settings"}})
	assertCanvasRowsFitWidth(t, out.String()[resizeOff:], 32, 12)

	// Expand back to 80x24 while still open, then drop connection: modal must auto-close before Reconnecting toast.
	expandOff := out.Len()
	winSrc.push(term.WinSize{Cols: 80, Rows: 24, WidthPx: 800, HeightPx: 480})
	waitForOutputAfter(t, outputExpect{out: out, offset: expandOff, wants: []string{"\x1b[24;1H", "Settings"}})

	dropOff := out.Len()
	close(dropFirstCh)
	waitForOutputAfter(t, outputExpect{out: out, offset: dropOff, wants: []string{"Reconnecting"}})
	waitForMatchingKittyGreenFrame(t, out)

	runCancel()
	waitForRunExit(t, runDone, "context cancel")
}

func TestAttachSettingsModalExitChordsRestoreTerminal(t *testing.T) {
	for _, tc := range []struct {
		name string
		seq  string
	}{
		{name: "CtrlBackslash", seq: "\x1b[92;5u"},
		{name: "CtrlQ", seq: "\x1b[113;5u"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			sockPath := filepath.Join(t.TempDir(), "settings-exit.sock")
			startSettingsTestDaemon(t, ctx, sockPath, make(chan struct{}), make(chan protocol.ControlMessage, 8))

			inR, inW := io.Pipe()
			t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
			out := &syncBuffer{}

			client := attach.NewClient(attach.Config{
				SocketPath: sockPath,
				Stdin:      inR,
				Stdout:     out,
				WinSize:    newFakeWinSizeSource(term.WinSize{Cols: 80, Rows: 24, WidthPx: 800, HeightPx: 480}),
			})
			t.Cleanup(func() { _ = client.Close() })

			runDone := make(chan error, 1)
			go func() { runDone <- client.Run(ctx) }()

			waitForMatchingKittyBlueFrame(t, out)
			openOff := out.Len()
			_, _ = io.WriteString(inW, "\x1b[44;5u")
			waitForOutputAfter(t, outputExpect{out: out, offset: openOff, wants: []string{"Settings"}})

			_, _ = io.WriteString(inW, tc.seq)
			waitForRunExit(t, runDone, tc.name+" inside Settings Modal")
			if !strings.Contains(out.String(), "\x1b[?1049l") {
				t.Fatalf("missing alt-screen restore after %s inside Settings Modal", tc.name)
			}
		})
	}
}

func startSettingsTestDaemon(
	t *testing.T,
	ctx context.Context,
	sockPath string,
	sendGreenCh <-chan struct{},
	ctrlCh chan<- protocol.ControlMessage,
) {
	t.Helper()
	daemon, err := serve.NewDaemon(serve.DaemonConfig{
		SocketPath: sockPath,
		QUICAddr:   serve.QUICAddrOff,
		OnSession: func(sessCtx context.Context, vs *serve.ViewingSession) error {
			_ = vs.Session.SendControl(sessCtx, protocol.ControlMessage{
				Type: protocol.MessageTypeWorkspaceState,
				WorkspaceState: &protocol.WorkspaceState{
					FocusedPageID: "u1",
					Pages: []protocol.PageSummary{
						{PageID: "u1", Space: protocol.UserSpace, Kind: protocol.WorkspaceUser, Title: "Docs", URL: "https://docs.test"},
					},
				},
			})
			_ = sendRawColorFrame(sessCtx, vs.Session, makeSolidBlueRGBA(64, 48))

			go func() {
				for {
					select {
					case <-sessCtx.Done():
						return
					case <-sendGreenCh:
						_ = sendRawColorFrame(sessCtx, vs.Session, makeSolidGreenRGBA(64, 48))
					}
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

func startGatedQUICDaemon(t *testing.T, ctx context.Context, sockPath string, releaseQUIC <-chan struct{}) {
	t.Helper()
	cert, err := transport.GenerateQUICCertificate()
	if err != nil {
		t.Fatalf("GenerateQUICCertificate() error = %v", err)
	}
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("ListenUDP() error = %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	listener, err := quic.Listen(pc, transport.ServerQUICTLSConfig(cert.TLSCert), transport.DefaultQUICConfig())
	if err != nil {
		t.Fatalf("quic.Listen() error = %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	quicAddr := pc.LocalAddr().String()
	const tok = "gated-quic-token"

	ipc := serve.NewIPCServer(sockPath)
	srvCtx, srvCancel := context.WithCancel(ctx)
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- ipc.Serve(srvCtx, func(connCtx context.Context, conn net.Conn) {
			if _, err := transport.ServerHandshake(connCtx, conn, func(ch protocol.ClientHello) protocol.ServerHello {
				return protocol.ServerHello{
					Version: protocol.Version,
					Codec:   string(media.CodecRaw),
					QUIC: &protocol.QUICBootstrap{
						Addrs:      []string{quicAddr},
						SPKISHA256: cert.SPKISHA256,
						Token:      tok,
					},
				}
			}); err != nil {
				return
			}
			sw := transport.NewSwitchableSession(transport.NewStreamSession(conn))
			defer sw.Close()

			_ = sw.SendControl(connCtx, protocol.ControlMessage{
				Type: protocol.MessageTypeWorkspaceState,
				WorkspaceState: &protocol.WorkspaceState{
					FocusedPageID: "u1",
					Pages:         []protocol.PageSummary{{PageID: "u1", Space: protocol.UserSpace, Kind: protocol.WorkspaceUser, Title: "Remote", URL: "https://remote.test"}},
				},
			})
			_ = sendRawColorFrame(connCtx, sw, makeSolidBlueRGBA(64, 48))

			go func() {
				select {
				case <-releaseQUIC:
				case <-connCtx.Done():
					return
				}
				qConn, err := listener.Accept(connCtx)
				if err != nil {
					return
				}
				_ = transport.AcceptQUICAuth(connCtx, qConn, func(token string) (transport.QUICUpgradeHooks, error) {
					pending, err := sw.BeginUpgrade()
					if err != nil {
						return transport.QUICUpgradeHooks{}, err
					}
					return transport.QUICUpgradeHooks{
						Commit: func(qs *transport.QUICSession) error { return pending.Commit(qs) },
						Abort:  pending.Abort,
					}, nil
				})
			}()

			<-connCtx.Done()
		})
	}()
	t.Cleanup(func() { srvCancel(); <-srvDone })
	<-ipc.Ready()
}

func assertNoControlMessages(t *testing.T, ctrlCh <-chan protocol.ControlMessage, phase string) {
	t.Helper()
	for {
		select {
		case msg := <-ctrlCh:
			t.Fatalf("unexpected control message %s: %+v", phase, msg)
		default:
			return
		}
	}
}

func assertCanvasRowsFitWidth(t *testing.T, raw string, maxCols, maxRows int) {
	t.Helper()
	curRow := 0
	var cur strings.Builder
	check := func() {
		if curRow <= term.TopBarRows {
			cur.Reset()
			return
		}
		if curRow > maxRows {
			t.Fatalf("rendered row %d exceeds maxRows %d", curRow, maxRows)
		}
		if w := utf8.RuneCountInString(cur.String()); w > maxCols {
			t.Fatalf("row %d rune width %d exceeds maxCols %d: %q", curRow, w, maxCols, cur.String())
		}
		cur.Reset()
	}
	for i := 0; i < len(raw); {
		if raw[i] == 0x1b && i+1 < len(raw) && raw[i+1] == '[' {
			start := i + 2
			end := start
			for end < len(raw) && (raw[end] < 0x40 || raw[end] > 0x7e) {
				end++
			}
			if end < len(raw) {
				if raw[end] == 'H' {
					if rStr, _, ok := strings.Cut(raw[start:end], ";"); ok {
						if r, err := strconv.Atoi(rStr); err == nil {
							check()
							curRow = r
						}
					}
				}
				i = end + 1
				continue
			}
		}
		if curRow > 0 {
			cur.WriteByte(raw[i])
		}
		i++
	}
	check()
}

func locateModalText(raw, needle string) (int, int) {
	curRow := 0
	var cur strings.Builder
	check := func() (int, int) {
		if curRow > term.TopBarRows {
			line := cur.String()
			if idx := strings.Index(line, needle); idx >= 0 {
				return curRow, utf8.RuneCountInString(line[:idx]) + 1
			}
		}
		cur.Reset()
		return 0, 0
	}
	for i := 0; i < len(raw); {
		if raw[i] == 0x1b && i+1 < len(raw) && raw[i+1] == '[' {
			start := i + 2
			end := start
			for end < len(raw) && (raw[end] < 0x40 || raw[end] > 0x7e) {
				end++
			}
			if end < len(raw) {
				if raw[end] == 'H' {
					if rStr, _, ok := strings.Cut(raw[start:end], ";"); ok {
						if r, err := strconv.Atoi(rStr); err == nil {
							if rHit, cHit := check(); rHit != 0 {
								return rHit, cHit
							}
							curRow = r
						}
					}
				}
				i = end + 1
				continue
			}
		}
		if curRow > 0 {
			cur.WriteByte(raw[i])
		}
		i++
	}
	return check()
}

func TestAttachSettingsModalDisplaysLivePipelineDiagnosticsFromDaemonAndViewer(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "diag.sock")
	statusUpdates := make(chan protocol.SessionStatus, 4)

	daemon, err := serve.NewDaemon(serve.DaemonConfig{
		SocketPath: sockPath,
		QUICAddr:   serve.QUICAddrOff,
		OnSession: func(sessCtx context.Context, vs *serve.ViewingSession) error {
			_ = vs.Session.SendControl(sessCtx, protocol.ControlMessage{
				Type: protocol.MessageTypeWorkspaceState,
				WorkspaceState: &protocol.WorkspaceState{
					FocusedPageID: "u1",
					Pages: []protocol.PageSummary{
						{PageID: "u1", Space: protocol.UserSpace, Kind: protocol.WorkspaceUser, Title: "Diag", URL: "https://diag.test"},
					},
				},
			})
			_ = vs.Session.SendControl(sessCtx, protocol.ControlMessage{
				Type: protocol.MessageTypeSessionStatus,
				SessionStatus: &protocol.SessionStatus{
					Codec:   "raw",
					Encoder: "raw",
					Quality: "balanced",
					Pipeline: &protocol.PipelineMetrics{
						FramesSent:    8,
						CaptureWaitMs: 3.4,
						EncodeMs:      1.7,
						SendMs:        0.5,
						QueueDepth:    1,
						QueueCapacity: 16,
						DroppedFrames: 0,
						ActiveMode:    "raw",
						CodecFrames:   map[string]uint64{"raw": 8},
					},
				},
			})
			_ = sendRawColorFrame(sessCtx, vs.Session, makeSolidBlueRGBA(64, 48))

			for {
				select {
				case <-sessCtx.Done():
					return nil
				case st := <-statusUpdates:
					cp := st
					_ = vs.Session.SendControl(sessCtx, protocol.ControlMessage{
						Type:          protocol.MessageTypeSessionStatus,
						SessionStatus: &cp,
					})
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewDaemon() error = %v", err)
	}
	runDaemonCtx, cancelDaemon := context.WithCancel(ctx)
	daemonDone := make(chan error, 1)
	go func() { daemonDone <- daemon.Run(runDaemonCtx) }()
	t.Cleanup(func() { cancelDaemon(); <-daemonDone })
	<-daemon.Ready()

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
	waitForOutputContains(t, out, "Diag")

	// Open Settings Modal via Ctrl+, and verify combined Host + Viewer pipeline diagnostics.
	openOff := out.Len()
	_, _ = io.WriteString(inW, "\x1b[44;5u")
	waitForOutputAfter(t, outputExpect{
		out:    out,
		offset: openOff,
		wants: []string{
			"Pipeline",
			"cap 3.4ms · enc 1.7ms · send 0.5ms",
			"dec ",
			"ren ",
			"fps",
			"1/16 · drop 0",
			"raw:8",
		},
	})

	// Push updated Host Daemon pipeline metrics while modal is open and confirm live refresh.
	updateOff := out.Len()
	statusUpdates <- protocol.SessionStatus{
		Codec:   "raw",
		Encoder: "raw",
		Quality: "balanced",
		Pipeline: &protocol.PipelineMetrics{
			FramesSent:    12,
			CaptureWaitMs: 4.1,
			EncodeMs:      1.9,
			SendMs:        0.6,
			QueueDepth:    2,
			QueueCapacity: 16,
			DroppedFrames: 2,
			ActiveMode:    "raw",
			CodecFrames:   map[string]uint64{"raw": 12},
		},
	}
	waitForOutputAfter(t, outputExpect{
		out:    out,
		offset: updateOff,
		wants: []string{
			"cap 4.1ms · enc 1.9ms · send 0.6ms",
			"2/16 · drop 2",
			"raw (raw:12)",
		},
	})

	runCancel()
	waitForRunExit(t, runDone, "context cancel")
}

func TestAttachSettingsModalIdleFPSDecaysToZeroWhileOpen(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "diag-idle.sock")
	startSettingsTestDaemon(t, ctx, sockPath, make(chan struct{}), make(chan protocol.ControlMessage, 8))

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
	waitForOutputContains(t, out, "Docs")

	// Open Settings Modal right after receiving the initial frame: FPS starts non-zero (1.0 fps).
	openOff := out.Len()
	_, _ = io.WriteString(inW, "\x1b[44;5u")
	waitForOutputAfter(t, outputExpect{
		out:    out,
		offset: openOff,
		wants:  []string{"Settings", "1.0 fps"},
	})

	// Without any incoming frames or SessionStatus updates, FPS must refresh and decay to 0.0 fps.
	idleOff := out.Len()
	waitForOutputAfter(t, outputExpect{
		out:    out,
		offset: idleOff,
		wants:  []string{"0.0 fps"},
	})

	// Once decayed to 0.0 fps with no new frames, periodic ticks must not spam redundant redraws.
	settledOff := out.Len()
	time.Sleep(650 * time.Millisecond)
	if out.Len() != settledOff {
		t.Fatalf("unexpected redundant modal redraw after FPS settled at 0.0 fps (+%d bytes)", out.Len()-settledOff)
	}

	runCancel()
	waitForRunExit(t, runDone, "context cancel")
}
