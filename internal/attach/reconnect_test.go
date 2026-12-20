package attach_test

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/attach"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/serve"
	"github.com/lw396/termcast-browser/internal/term"
	"github.com/lw396/termcast-browser/internal/transport"
)

func TestReconnectPolicyBackoffSchedule(t *testing.T) {
	var p attach.ReconnectPolicy
	want := []time.Duration{
		1 * time.Second,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		10 * time.Second,
		10 * time.Second,
	}
	for i, w := range want {
		if got := p.Delay(i); got != w {
			t.Fatalf("Delay(%d) = %s, want %s", i, got, w)
		}
	}
}

func TestAttachPreemptedExitsCleanlyWithoutReconnecting(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "preempt-no-loop.sock")
	var sessionsStarted atomic.Int32
	startAttachQUICDaemon(t, ctx, serve.DaemonConfig{
		SocketPath: sockPath,
		QUICAddr:   serve.QUICAddrOff,
		OnSession: func(sessCtx context.Context, vs *serve.ViewingSession) error {
			n := sessionsStarted.Add(1)
			_ = vs.Session.SendControl(sessCtx, protocol.ControlMessage{
				Type: protocol.MessageTypeWorkspaceState,
				WorkspaceState: &protocol.WorkspaceState{
					FocusedPageID: "p1",
					Pages:         []protocol.PageSummary{{PageID: "p1", Kind: protocol.WorkspaceUser, Title: "Home", URL: "https://example.test"}},
				},
			})
			_ = sendRawColorFrame(sessCtx, vs.Session, makeSolidBlueRGBA(64, 48))
			if n == 2 {
				for {
					msg, err := vs.Session.RecvControl(sessCtx)
					if err != nil {
						return err
					}
					if err := vs.Session.SendControl(sessCtx, msg); err != nil {
						return err
					}
				}
			}
			<-sessCtx.Done()
			return nil
		},
	})

	var dialCount atomic.Int32
	inR, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
	out := &syncBuffer{}

	c1 := attach.NewClient(attach.Config{
		SocketPath: sockPath,
		Stdin:      inR,
		Stdout:     out,
		WinSize:    newFakeWinSizeSource(term.WinSize{Cols: 80, Rows: 24, WidthPx: 640, HeightPx: 480}),
		Reconnect: attach.ReconnectPolicy{
			InitialDelay: 20 * time.Millisecond,
			MaxDelay:     80 * time.Millisecond,
		},
		DialLocal: func(dialCtx context.Context) (io.ReadWriteCloser, error) {
			dialCount.Add(1)
			return serve.DialSocket(dialCtx, sockPath)
		},
	})
	t.Cleanup(func() { _ = c1.Close() })

	runDone := make(chan error, 1)
	go func() { runDone <- c1.Run(ctx) }()

	waitForMatchingKittyBlueFrame(t, out)

	// Connect second viewer to preempt c1.
	c2 := attach.NewClient(attach.Config{SocketPath: sockPath})
	t.Cleanup(func() { _ = c2.Close() })
	if _, err := c2.Connect(ctx); err != nil {
		t.Fatalf("c2.Connect() error = %v", err)
	}

	waitForRunExit(t, runDone, "session_preempted")
	if !strings.Contains(out.String(), "\x1b[?1049l") {
		t.Fatal("preempted viewer did not restore terminal alt-screen")
	}

	// Wait past several reconnect intervals to ensure c1 never reconnects or preempts c2.
	time.Sleep(150 * time.Millisecond)
	if got := dialCount.Load(); got != 1 {
		t.Fatalf("preempted viewer dialCount = %d, want 1 (must never reconnect)", got)
	}
	if got := sessionsStarted.Load(); got != 2 {
		t.Fatalf("daemon sessionsStarted = %d, want 2", got)
	}
	if state, err := c2.Session().RecvControl(ctx); err != nil || state.Type != protocol.MessageTypeWorkspaceState {
		t.Fatalf("c2 initial control = (%+v, %v), want workspace_state", state, err)
	}
	assertMouseEcho(t, ctx, c2, protocol.MouseEvent{X: 10, Y: 20})
}

func TestAttachUnexpectedDisconnectAutoReconnectsAndRestoresFocusedPage(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "reconnect-focus.sock")
	dropFirstCh := make(chan struct{})
	selectedPageCh := make(chan string, 4)
	gotKeyCh := make(chan protocol.KeyEvent, 4)
	var connNum atomic.Int32

	ipc := serve.NewIPCServer(sockPath)
	srvCtx, srvCancel := context.WithCancel(ctx)
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- ipc.Serve(srvCtx, func(connCtx context.Context, conn net.Conn) {
			n := connNum.Add(1)
			res, err := transport.ServerHandshake(connCtx, conn, func(ch protocol.ClientHello) protocol.ServerHello {
				return protocol.ServerHello{Version: protocol.Version, Codec: string(media.CodecRaw)}
			})
			if err != nil {
				return
			}
			_ = res
			sess := transport.NewStreamSession(conn)
			defer sess.Close()

			pages := []protocol.PageSummary{
				{PageID: "page-a", Kind: protocol.WorkspaceUser, Title: "Tab A", URL: "https://a.test"},
				{PageID: "page-b", Kind: protocol.WorkspaceUser, Title: "Tab B", URL: "https://b.test"},
			}
			if n == 1 {
				_ = sess.SendControl(connCtx, protocol.ControlMessage{
					Type:           protocol.MessageTypeWorkspaceState,
					WorkspaceState: &protocol.WorkspaceState{FocusedPageID: "page-b", Pages: pages},
				})
				_ = sendRawColorFrame(connCtx, sess, makeSolidBlueRGBA(64, 48))
				select {
				case <-dropFirstCh:
				case <-connCtx.Done():
				}
				return
			}

			// Reconnected session initially reports page-a focused while page-b still exists.
			_ = sess.SendControl(connCtx, protocol.ControlMessage{
				Type:           protocol.MessageTypeWorkspaceState,
				WorkspaceState: &protocol.WorkspaceState{FocusedPageID: "page-a", Pages: pages},
			})
			_ = sendRawColorFrame(connCtx, sess, makeSolidGreenRGBA(64, 48))
			for {
				msg, err := sess.RecvControl(connCtx)
				if err != nil {
					return
				}
				if msg.Type == protocol.MessageTypeTab && msg.Tab != nil && msg.Tab.Action == protocol.TabSelect {
					selectedPageCh <- msg.Tab.PageID
					_ = sess.SendControl(connCtx, protocol.ControlMessage{
						Type:           protocol.MessageTypeWorkspaceState,
						WorkspaceState: &protocol.WorkspaceState{FocusedPageID: msg.Tab.PageID, Pages: pages},
					})
				}
				if msg.Type == protocol.MessageTypeKey && msg.Key != nil {
					gotKeyCh <- *msg.Key
				}
			}
		})
	}()
	t.Cleanup(func() { srvCancel(); <-srvDone })
	<-ipc.Ready()

	var dialAttempts atomic.Int32
	inR, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
	out := &syncBuffer{}
	runCtx, runCancel := context.WithCancel(ctx)

	client := attach.NewClient(attach.Config{
		SocketPath: sockPath,
		Stdin:      inR,
		Stdout:     out,
		WinSize:    newFakeWinSizeSource(term.WinSize{Cols: 80, Rows: 24, WidthPx: 640, HeightPx: 480}),
		Reconnect: attach.ReconnectPolicy{
			InitialDelay: 40 * time.Millisecond,
			MaxDelay:     160 * time.Millisecond,
			TickInterval: 20 * time.Millisecond,
		},
		DialLocal: func(dialCtx context.Context) (io.ReadWriteCloser, error) {
			attempt := dialAttempts.Add(1)
			// Fail first reconnect attempt to exercise exponential backoff + reconnect status display.
			if attempt == 2 {
				return nil, errors.New("temporary dial failure")
			}
			return serve.DialSocket(dialCtx, sockPath)
		},
	})
	t.Cleanup(func() { _ = client.Close() })

	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(runCtx) }()

	waitForMatchingKittyBlueFrame(t, out)
	waitForOutputContains(t, out, "Tab B")

	// Trigger unexpected disconnect on connection 1.
	beforeDrop := out.Len()
	close(dropFirstCh)

	waitForOutputAfter(t, outputExpect{out: out, offset: beforeDrop, wants: []string{"Reconnecting"}})
	if strings.Contains(out.String(), "\x1b[?1049l") {
		t.Fatal("viewer exited alt-screen during unexpected disconnect")
	}

	// Viewer must auto-reconnect, restore Focused Page page-b, render new green frame, and forward keys.
	select {
	case restoredID := <-selectedPageCh:
		if restoredID != "page-b" {
			t.Fatalf("restored Focused Page = %q, want page-b", restoredID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Viewer to restore previous Focused Page")
	}

	waitForMatchingKittyGreenFrame(t, out)

	if _, err := io.WriteString(inW, "\x1b[122u"); err != nil {
		t.Fatalf("write key after reconnect error = %v", err)
	}
	select {
	case key := <-gotKeyCh:
		if key.Key != "z" {
			t.Fatalf("key after reconnect = %+v, want z", key)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for key after reconnect")
	}

	runCancel()
	if err := <-runDone; err != nil {
		t.Fatalf("client.Run() shutdown error = %v", err)
	}
}

func TestAttachReconnectBackoffRetryNowWithRAndCancelKeys(t *testing.T) {
	t.Run("RRetriesImmediatelyDuringBackoff", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		sockPath := filepath.Join(t.TempDir(), "retry-now.sock")
		dropFirstCh := make(chan struct{})
		reconnectedCh := make(chan struct{}, 1)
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
				if n == 1 {
					_ = sendRawColorFrame(connCtx, sess, makeSolidBlueRGBA(64, 48))
					select {
					case <-dropFirstCh:
					case <-connCtx.Done():
					}
					return
				}
				select {
				case reconnectedCh <- struct{}{}:
				default:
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
		runCtx, runCancel := context.WithCancel(ctx)

		client := attach.NewClient(attach.Config{
			SocketPath: sockPath,
			Stdin:      inR,
			Stdout:     out,
			WinSize:    newFakeWinSizeSource(term.WinSize{Cols: 80, Rows: 24, WidthPx: 640, HeightPx: 480}),
			Reconnect: attach.ReconnectPolicy{
				InitialDelay: 10 * time.Second,
				MaxDelay:     10 * time.Second,
				TickInterval: 1 * time.Second,
			},
			DialLocal: func(dialCtx context.Context) (io.ReadWriteCloser, error) {
				return serve.DialSocket(dialCtx, sockPath)
			},
		})
		t.Cleanup(func() { _ = client.Close() })

		runDone := make(chan error, 1)
		go func() { runDone <- client.Run(runCtx) }()

		waitForMatchingKittyBlueFrame(t, out)
		beforeDrop := out.Len()
		close(dropFirstCh)

		waitForOutputAfter(t, outputExpect{out: out, offset: beforeDrop, wants: []string{"Reconnecting in 10s"}})

		// Press 'r' (Kitty protocol) to retry immediately instead of waiting 10s.
		start := time.Now()
		if _, err := io.WriteString(inW, "\x1b[114u"); err != nil {
			t.Fatalf("write 'r' error = %v", err)
		}
		select {
		case <-reconnectedCh:
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Fatalf("immediate retry took %s, want < 2s", elapsed)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for immediate reconnect after pressing r")
		}
		waitForMatchingKittyGreenFrame(t, out)

		runCancel()
		if err := <-runDone; err != nil {
			t.Fatalf("client.Run() shutdown error = %v", err)
		}
	})

	for _, tc := range []struct {
		name string
		seq  string
	}{
		{name: "CtrlQExitsDuringBackoff", seq: "\x1b[113;5u"},
		{name: "CtrlBackslashExitsDuringBackoff", seq: "\x1b[92;5u"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			sockPath := filepath.Join(t.TempDir(), "cancel-backoff.sock")
			dropFirstCh := make(chan struct{})

			ipc := serve.NewIPCServer(sockPath)
			srvCtx, srvCancel := context.WithCancel(ctx)
			srvDone := make(chan error, 1)
			go func() {
				srvDone <- ipc.Serve(srvCtx, func(connCtx context.Context, conn net.Conn) {
					if _, err := transport.ServerHandshake(connCtx, conn, func(ch protocol.ClientHello) protocol.ServerHello {
						return protocol.ServerHello{Version: protocol.Version, Codec: string(media.CodecRaw)}
					}); err != nil {
						return
					}
					sess := transport.NewStreamSession(conn)
					defer sess.Close()
					_ = sendRawColorFrame(connCtx, sess, makeSolidBlueRGBA(64, 48))
					select {
					case <-dropFirstCh:
					case <-connCtx.Done():
					}
				})
			}()
			t.Cleanup(func() { srvCancel(); <-srvDone })
			<-ipc.Ready()

			inR, inW := io.Pipe()
			t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
			out := &syncBuffer{}

			client := attach.NewClient(attach.Config{
				SocketPath: sockPath,
				Stdin:      inR,
				Stdout:     out,
				WinSize:    newFakeWinSizeSource(term.WinSize{Cols: 80, Rows: 24, WidthPx: 640, HeightPx: 480}),
				Reconnect: attach.ReconnectPolicy{
					InitialDelay: 10 * time.Second,
					MaxDelay:     10 * time.Second,
				},
				DialLocal: func(dialCtx context.Context) (io.ReadWriteCloser, error) {
					return serve.DialSocket(dialCtx, sockPath)
				},
			})
			t.Cleanup(func() { _ = client.Close() })

			runDone := make(chan error, 1)
			go func() { runDone <- client.Run(ctx) }()

			waitForMatchingKittyBlueFrame(t, out)
			beforeDrop := out.Len()
			close(dropFirstCh)
			waitForOutputAfter(t, outputExpect{out: out, offset: beforeDrop, wants: []string{"Reconnecting"}})

			if _, err := io.WriteString(inW, tc.seq); err != nil {
				t.Fatalf("write cancel key error = %v", err)
			}
			waitForRunExit(t, runDone, tc.name)
			if !strings.Contains(out.String(), "\x1b[?1049l") {
				t.Fatalf("%s did not emit alt-screen exit sequence", tc.name)
			}
		})
	}
}

func TestAttachQUICDisconnectAutoReconnectsAndReupgrades(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping subprocess build test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()

	env := newAttachTestEnv(t, ctx)
	sshExitMarker := filepath.Join(t.TempDir(), "ssh-quic-reconnect-exited")
	sshShim := writeTrackingSSHHelper(t, sshExitMarker)

	var sessNum atomic.Int32
	dropFirstQUIC := make(chan struct{})
	gotKeyCh := make(chan protocol.KeyEvent, 4)

	var mu sync.Mutex
	var firstSess transport.Session

	startAttachQUICDaemon(t, ctx, serve.DaemonConfig{
		SocketPath: env.sockPath,
		QUICAddr:   "127.0.0.1:0",
		OnSession: func(sessCtx context.Context, vs *serve.ViewingSession) error {
			n := sessNum.Add(1)
			if n == 1 {
				mu.Lock()
				firstSess = vs.Session
				mu.Unlock()
			}
			enc, err := media.NewFFmpegEncoder(media.EncoderConfig{
				Codec: media.Codec(vs.ServerHello.Codec), Width: 64, Height: 48, FPS: 15,
			})
			if err != nil {
				return err
			}
			defer enc.Close()

			color := makeSolidBlueRGBA(64, 48)
			if n >= 2 {
				color = makeSolidGreenRGBA(64, 48)
			}
			if err := sendSolidFramePacket(sessCtx, vs.Session, enc, color, 16*time.Millisecond); err != nil {
				return err
			}

			go func() {
				for {
					select {
					case <-sessCtx.Done():
						return
					case <-vs.KeyFrameRequests:
						enc.RequestKeyFrame()
						_ = sendSolidFramePacket(sessCtx, vs.Session, enc, color, 32*time.Millisecond)
					}
				}
			}()

			if n == 1 {
				select {
				case <-dropFirstQUIC:
					return errors.New("simulated quic transport drop")
				case <-sessCtx.Done():
					return nil
				}
			}

			for {
				msg, err := vs.Session.RecvControl(sessCtx)
				if err != nil {
					return err
				}
				if msg.Type == protocol.MessageTypeKey && msg.Key != nil {
					gotKeyCh <- *msg.Key
				}
			}
		},
	})

	inR, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
	out := &syncBuffer{}
	runCtx, runCancel := context.WithCancel(ctx)

	client := attach.NewClient(attach.Config{
		Host:            "quic-reconnect-host",
		SSHBin:          sshShim,
		RemoteBin:       env.binPath,
		SocketPath:      env.sockPath,
		QUICDialTimeout: 300 * time.Millisecond,
		Stdin:           inR,
		Stdout:          out,
		WinSize:         newFakeWinSizeSource(term.WinSize{Cols: 80, Rows: 24, WidthPx: 640, HeightPx: 480}),
		Reconnect: attach.ReconnectPolicy{
			InitialDelay: 40 * time.Millisecond,
			MaxDelay:     160 * time.Millisecond,
			TickInterval: 20 * time.Millisecond,
		},
	})
	t.Cleanup(func() { _ = client.Close() })

	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(runCtx) }()

	// Wait for initial frame AND QUIC hot-upgrade (SSH exits).
	waitForMatchingKittyBlueFrame(t, out)
	waitForFileExists(t, sshExitMarker, 3*time.Second)

	// Remove marker so we can verify the reconnected session ALSO hot-upgrades to QUIC and closes SSH.
	_ = os.Remove(sshExitMarker)

	// Drop the QUIC session unexpectedly (no session_preempted).
	beforeDrop := out.Len()
	close(dropFirstQUIC)
	mu.Lock()
	if firstSess != nil {
		_ = firstSess.Close()
	}
	mu.Unlock()

	waitForOutputAfter(t, outputExpect{out: out, offset: beforeDrop, wants: []string{"Reconnecting"}})
	waitForMatchingKittyGreenFrame(t, out)
	waitForFileExists(t, sshExitMarker, 3*time.Second)

	if _, err := io.WriteString(inW, "\x1b[113u"); err != nil {
		t.Fatalf("write key over reconnected QUIC error = %v", err)
	}
	select {
	case got := <-gotKeyCh:
		if got.Key != "q" {
			t.Fatalf("got key = %+v, want q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for key over reconnected QUIC session")
	}

	runCancel()
	if err := <-runDone; err != nil {
		t.Fatalf("client.Run() shutdown error = %v", err)
	}
}

func TestAttachReconnectSkipsFocusedPageRestoreWhenTabClosed(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "reconnect-closed-tab.sock")
	dropFirstCh := make(chan struct{})
	gotTabSelect := make(chan string, 4)
	gotKeyCh := make(chan protocol.KeyEvent, 4)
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

			if n == 1 {
				_ = sess.SendControl(connCtx, protocol.ControlMessage{
					Type: protocol.MessageTypeWorkspaceState,
					WorkspaceState: &protocol.WorkspaceState{
						FocusedPageID: "page-gone",
						Pages: []protocol.PageSummary{
							{PageID: "page-a", Kind: protocol.WorkspaceUser, Title: "Tab A", URL: "https://a.test"},
							{PageID: "page-gone", Kind: protocol.WorkspaceUser, Title: "Gone", URL: "https://gone.test"},
						},
					},
				})
				_ = sendRawColorFrame(connCtx, sess, makeSolidBlueRGBA(64, 48))
				select {
				case <-dropFirstCh:
				case <-connCtx.Done():
				}
				return
			}

			// Reconnected session no longer has page-gone.
			_ = sess.SendControl(connCtx, protocol.ControlMessage{
				Type: protocol.MessageTypeWorkspaceState,
				WorkspaceState: &protocol.WorkspaceState{
					FocusedPageID: "page-a",
					Pages:         []protocol.PageSummary{{PageID: "page-a", Kind: protocol.WorkspaceUser, Title: "Tab A", URL: "https://a.test"}},
				},
			})
			_ = sendRawColorFrame(connCtx, sess, makeSolidGreenRGBA(64, 48))
			for {
				msg, err := sess.RecvControl(connCtx)
				if err != nil {
					return
				}
				if msg.Type == protocol.MessageTypeTab && msg.Tab != nil {
					gotTabSelect <- msg.Tab.PageID
				}
				if msg.Type == protocol.MessageTypeKey && msg.Key != nil {
					gotKeyCh <- *msg.Key
				}
			}
		})
	}()
	t.Cleanup(func() { srvCancel(); <-srvDone })
	<-ipc.Ready()

	inR, inW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
	out := &syncBuffer{}
	runCtx, runCancel := context.WithCancel(ctx)

	client := attach.NewClient(attach.Config{
		SocketPath: sockPath,
		Stdin:      inR,
		Stdout:     out,
		WinSize:    newFakeWinSizeSource(term.WinSize{Cols: 80, Rows: 24, WidthPx: 640, HeightPx: 480}),
		Reconnect: attach.ReconnectPolicy{
			InitialDelay: 30 * time.Millisecond,
			MaxDelay:     60 * time.Millisecond,
		},
		DialLocal: func(dialCtx context.Context) (io.ReadWriteCloser, error) {
			return serve.DialSocket(dialCtx, sockPath)
		},
	})
	t.Cleanup(func() { _ = client.Close() })

	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(runCtx) }()

	waitForMatchingKittyBlueFrame(t, out)
	close(dropFirstCh)
	waitForMatchingKittyGreenFrame(t, out)

	if _, err := io.WriteString(inW, "k"); err != nil {
		t.Fatalf("write key error = %v", err)
	}
	select {
	case <-gotKeyCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for key after reconnect")
	}
	select {
	case id := <-gotTabSelect:
		t.Fatalf("unexpected TabSelect(%q) for missing page", id)
	default:
	}

	runCancel()
	if err := <-runDone; err != nil {
		t.Fatalf("client.Run() shutdown error = %v", err)
	}
}

func sendRawColorFrame(ctx context.Context, sess transport.Session, rgba []byte) error {
	enc, err := media.NewEncoder(media.EncoderConfig{Codec: media.CodecRaw})
	if err != nil {
		return err
	}
	defer enc.Close()

	pkt, err := enc.Encode(&media.Frame{
		Width:     64,
		Height:    48,
		Stride:    64 * 4,
		Format:    media.PixelFormatRGBA,
		Data:      rgba,
		Timestamp: 16 * time.Millisecond,
	})
	if err != nil {
		return err
	}
	return sess.SendVideo(ctx, transport.VideoPacket{
		Codec:     string(pkt.Codec),
		Data:      pkt.Data,
		Timestamp: pkt.Timestamp,
		KeyFrame:  pkt.KeyFrame,
	})
}
