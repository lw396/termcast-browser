//go:build linux

package e2e

import (
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/transport"
)

func TestE2EQUICHotUpgradeClosesSSHAndContinuesFramesAndClicksOverPTY(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()

	page := NewInteractionPage(t)
	h := NewHarness(t, testBinaryPath)
	h.StartServeReady(t, ctx, "--quic-addr", "127.0.0.1:0", "--initial-url", page.URL, "--codec", "vp8")
	daemonPID := waitForDaemonPID(t, h)

	shim := WriteTrackingSSHShim(t, h.TempDir)
	viewer, err := h.StartAttachWithSSHBin(t, AttachSSHOptions{
		SSHBin:    shim.BinPath,
		Size:      pty.Winsize{Cols: 80, Rows: 24, X: 800, Y: 480},
		ExtraArgs: []string{"--codec", "vp8"},
	})
	if err != nil {
		t.Fatalf("StartAttachWithSSHBin() error = %v", err)
	}
	defer viewer.Close()

	waitForRawMode(t, viewer)
	page.WaitFor(t, 10*time.Second, func(s InteractionState) bool { return s.InnerWidth == 800 && s.InnerHeight == 440 })
	waitForKittyDimensions(t, viewer, image.Pt(800, 440))

	// SSH subprocess must exit cleanly on its own once QUIC hot-upgrade completes.
	shim.WaitExited(t, 5*time.Second)

	// After SSH has closed, clicks, typing, and resize frames must continue seamlessly over QUIC.
	if _, err := viewer.Write([]byte("\x1b[<0;12;5M\x1b[<0;12;5m\x1b[104u\x1b[105u")); err != nil {
		t.Fatalf("Write(click+type after QUIC upgrade) error = %v", err)
	}
	page.WaitFor(t, 5*time.Second, func(s InteractionState) bool {
		return s.Clicks >= 1 && s.Text == "hi"
	})

	if err := viewer.Resize(pty.Winsize{Cols: 60, Rows: 20, X: 600, Y: 400}); err != nil {
		t.Fatalf("Resize() after QUIC upgrade error = %v", err)
	}
	page.WaitFor(t, 5*time.Second, func(s InteractionState) bool { return s.InnerWidth == 600 && s.InnerHeight == 360 })
	waitForKittyDimensions(t, viewer, image.Pt(600, 360))

	verifyCtrlBackslashExitAndDaemonSurvival(t, ctx, safeExitCheck{
		h: h, viewer: viewer, page: page, daemonPID: daemonPID,
	})
}

func TestE2EQUICSilentSSHFallbackWhenOffOrUDPBlockedOverPTY(t *testing.T) {
	t.Run("ServerQUICOff", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
		defer cancel()

		page := NewInteractionPage(t)
		h := NewHarness(t, testBinaryPath)
		h.StartServeReady(t, ctx, "--quic-addr", "off", "--initial-url", page.URL, "--codec", "vp8")
		daemonPID := waitForDaemonPID(t, h)

		shim := WriteTrackingSSHShim(t, h.TempDir)
		viewer, err := h.StartAttachWithSSHBin(t, AttachSSHOptions{
		SSHBin:    shim.BinPath,
		Size:      pty.Winsize{Cols: 80, Rows: 24, X: 800, Y: 480},
		ExtraArgs: []string{"--codec", "vp8"},
	})
		if err != nil {
			t.Fatalf("StartAttachWithSSHBin() error = %v", err)
		}
		defer viewer.Close()

		waitForRawMode(t, viewer)
		waitForKittyDimensions(t, viewer, image.Pt(800, 440))

		// Wait past the 300ms QUIC dial window and verify SSH stays open and interactive.
		time.Sleep(500 * time.Millisecond)
		if shim.Exited() {
			t.Fatal("SSH shim exited unexpectedly when --quic-addr=off")
		}

		if _, err := viewer.Write([]byte("\x1b[<0;12;5M\x1b[<0;12;5m")); err != nil {
			t.Fatalf("Write(click) error = %v", err)
		}
		page.WaitFor(t, 5*time.Second, func(s InteractionState) bool { return s.Clicks >= 1 })

		verifyCtrlBackslashExitAndDaemonSurvival(t, ctx, safeExitCheck{
			h: h, viewer: viewer, page: page, daemonPID: daemonPID,
		})
	})

	t.Run("UDPBlockedBlackhole", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
		defer cancel()

		page := NewInteractionPage(t)
		h := NewHarness(t, testBinaryPath)
		h.StartServeReady(t, ctx, "--quic-addr", "127.0.0.1:0", "--initial-url", page.URL, "--codec", "vp8")
		daemonPID := waitForDaemonPID(t, h)

		// Rewrite ServerHello.QUIC.Addrs through a local proxy socket so the Viewer's UDP probes hit a blackhole.
		blackholeAddr := StartUDPBlackhole(t)
		proxySock := startQUICBlackholeRewriteProxy(t, ctx, h.SocketPath, blackholeAddr)

		shim := WriteTrackingSSHShim(t, h.TempDir)
		args := []string{
			"attach",
			"--ssh-bin", shim.BinPath,
			"--remote-bin", h.BinaryPath,
			"--socket", proxySock,
			"--codec", "vp8",
			"e2e-host",
		}
		viewer, err := StartPTY(ctx, PTYConfig{
			Command: h.BinaryPath,
			Args:    args,
			Env:     h.Env(),
			Size:    pty.Winsize{Cols: 80, Rows: 24, X: 800, Y: 480},
		})
		if err != nil {
			t.Fatalf("StartPTY(blackhole) error = %v", err)
		}
		defer viewer.Close()

		waitForRawMode(t, viewer)
		waitForKittyDimensions(t, viewer, image.Pt(800, 440))

		// Wait past the 300ms QUIC dial timeout: Viewer must remain seamlessly on SSH with clicks working.
		time.Sleep(500 * time.Millisecond)
		if shim.Exited() {
			t.Fatal("SSH shim exited unexpectedly when UDP was blackholed")
		}

		if _, err := viewer.Write([]byte("\x1b[<0;12;5M\x1b[<0;12;5m")); err != nil {
			t.Fatalf("Write(click) error = %v", err)
		}
		page.WaitFor(t, 5*time.Second, func(s InteractionState) bool { return s.Clicks >= 1 })

		verifyCtrlBackslashExitAndDaemonSurvival(t, ctx, safeExitCheck{
			h: h, viewer: viewer, page: page, daemonPID: daemonPID,
		})
	})
}

func TestE2EQUICSecurityRejectionAndPhase1Version1Compat(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	page := NewInteractionPage(t)
	h := NewHarness(t, testBinaryPath)
	h.StartServeReady(t, ctx, "--quic-addr", "127.0.0.1:0", "--initial-url", page.URL, "--codec", "vp8")

	// 1. Phase 1 client (Version=1 without QUIC capability) gets no QUIC offer and stays on SSH.
	p1Conn, err := net.DialTimeout("unix", h.SocketPath, 2*time.Second)
	if err != nil {
		t.Fatalf("dial Phase 1 unix socket: %v", err)
	}
	p1Hello, err := transport.ClientHandshake(ctx, p1Conn, protocol.ClientHello{
		Version: protocol.Version,
		Codecs:  []string{"vp8"},
	})
	if err != nil {
		_ = p1Conn.Close()
		t.Fatalf("Phase 1 ClientHandshake() error = %v", err)
	}
	if p1Hello.QUIC != nil {
		_ = p1Conn.Close()
		t.Fatalf("Phase 1 ServerHello.QUIC = %+v, want nil", p1Hello.QUIC)
	}
	p1Sess := transport.NewStreamSession(p1Conn)
	if msg, err := p1Sess.RecvControl(ctx); err != nil || msg.Type != protocol.MessageTypeWorkspaceState {
		_ = p1Sess.Close()
		t.Fatalf("Phase 1 initial control = (%+v, %v), want workspace_state", msg, err)
	}
	_ = p1Sess.Close()

	// 2. Phase 2 client: bad token and wrong SPKI are rejected while SSH remains healthy;
	// valid upgrade succeeds once and token replay is rejected.
	p2Conn, err := net.DialTimeout("unix", h.SocketPath, 2*time.Second)
	if err != nil {
		t.Fatalf("dial Phase 2 unix socket: %v", err)
	}
	p2Hello, err := transport.ClientHandshake(ctx, p2Conn, protocol.ClientHello{
		Version: protocol.Version,
		Codecs:  []string{"vp8"},
		QUIC:    true,
	})
	if err != nil {
		_ = p2Conn.Close()
		t.Fatalf("Phase 2 ClientHandshake() error = %v", err)
	}
	if p2Hello.QUIC == nil || len(p2Hello.QUIC.Addrs) == 0 {
		_ = p2Conn.Close()
		t.Fatalf("Phase 2 ServerHello.QUIC = %+v, want non-empty addrs", p2Hello.QUIC)
	}
	p2SSH := transport.NewStreamSession(p2Conn)
	defer p2SSH.Close()

	if _, err := transport.DialQUIC(ctx, transport.QUICDialConfig{
		Addr:       p2Hello.QUIC.Addrs[0],
		SPKISHA256: p2Hello.QUIC.SPKISHA256,
		Token:      "bad-token",
	}); err == nil {
		t.Fatal("DialQUIC(bad token) succeeded, want rejection")
	}

	wrongSPKI := strings.Repeat("f", 64)
	if wrongSPKI == p2Hello.QUIC.SPKISHA256 {
		wrongSPKI = strings.Repeat("e", 64)
	}
	if _, err := transport.DialQUIC(ctx, transport.QUICDialConfig{
		Addr:       p2Hello.QUIC.Addrs[0],
		SPKISHA256: wrongSPKI,
		Token:      p2Hello.QUIC.Token,
	}); err == nil {
		t.Fatal("DialQUIC(wrong SPKI) succeeded, want rejection")
	}

	// Valid upgrade succeeds once.
	pending, err := transport.DialQUIC(ctx, transport.QUICDialConfig{
		Addr:       p2Hello.QUIC.Addrs[0],
		SPKISHA256: p2Hello.QUIC.SPKISHA256,
		Token:      p2Hello.QUIC.Token,
	})
	if err != nil {
		t.Fatalf("DialQUIC(valid) error = %v", err)
	}
	quicSess, err := pending.Commit(ctx)
	if err != nil {
		t.Fatalf("Commit() error = %v", err)
	}
	defer quicSess.Close()

	// Replay of the same token must fail.
	if _, err := transport.DialQUIC(ctx, transport.QUICDialConfig{
		Addr:       p2Hello.QUIC.Addrs[0],
		SPKISHA256: p2Hello.QUIC.SPKISHA256,
		Token:      p2Hello.QUIC.Token,
	}); err == nil {
		t.Fatal("DialQUIC(replayed token) succeeded, want rejection")
	}

	// Upgraded QUIC session still receives video packets from the real browser.
	readCtx, readCancel := context.WithTimeout(ctx, 5*time.Second)
	defer readCancel()
	if pkt, err := quicSess.RecvVideo(readCtx); err != nil || len(pkt.Data) == 0 {
		t.Fatalf("quicSess.RecvVideo() = (%d bytes, %v), want video frame", len(pkt.Data), err)
	}
}

func startQUICBlackholeRewriteProxy(t *testing.T, ctx context.Context, upstreamSock, blackholeAddr string) string {
	t.Helper()
	proxySock := upstreamSock + ".blackhole"
	_ = os.Remove(proxySock)

	ln, err := net.Listen("unix", proxySock)
	if err != nil {
		t.Fatalf("listen proxy unix socket: %v", err)
	}
	t.Cleanup(func() {
		_ = ln.Close()
		_ = os.Remove(proxySock)
	})

	go func() {
		for {
			clientConn, err := ln.Accept()
			if err != nil {
				return
			}
			go proxyRewriteServerHelloQUIC(ctx, clientConn, upstreamSock, blackholeAddr)
		}
	}()
	return proxySock
}

func proxyRewriteServerHelloQUIC(ctx context.Context, clientConn net.Conn, upstreamSock, blackholeAddr string) {
	defer clientConn.Close()
	serverConn, err := net.DialTimeout("unix", upstreamSock, 2*time.Second)
	if err != nil {
		return
	}
	defer serverConn.Close()

	// Forward ClientHello frame verbatim from client -> server.
	kind, payload, err := readWireFrame(clientConn)
	if err != nil {
		return
	}
	if err := writeWireFrame(serverConn, kind, payload); err != nil {
		return
	}

	// Read ServerHello from server, rewrite QUIC addrs to blackhole, and forward to client.
	sKind, sPayload, err := readWireFrame(serverConn)
	if err != nil {
		return
	}
	if sKind == 2 {
		if hello, err := protocol.UnmarshalServerHello(sPayload); err == nil && hello.QUIC != nil {
			hello.QUIC.Addrs = []string{blackholeAddr}
			hello.QUIC.Port = 0
			if rewritten, err := hello.Marshal(); err == nil {
				sPayload = rewritten
			}
		}
	}
	if err := writeWireFrame(clientConn, sKind, sPayload); err != nil {
		return
	}

	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(serverConn, clientConn)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(clientConn, serverConn)
		done <- struct{}{}
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func readWireFrame(r io.Reader) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[1:5])
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return hdr[0], payload, nil
}

func writeWireFrame(w io.Writer, kind byte, payload []byte) error {
	buf := make([]byte, 5+len(payload))
	buf[0] = kind
	binary.BigEndian.PutUint32(buf[1:5], uint32(len(payload)))
	copy(buf[5:], payload)
	_, err := w.Write(buf)
	if err != nil {
		return fmt.Errorf("write wire frame: %w", err)
	}
	return nil
}
