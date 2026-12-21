package serve

import (
	"context"
	"net"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/transport"
)

func TestDaemonQUICListenConfigFallbackExplicitAndOff(t *testing.T) {
	t.Run("OffDisablesQUIC", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		sockPath := filepath.Join(t.TempDir(), "off.sock")
		daemon := startQUICTestDaemon(t, ctx, DaemonConfig{
			SocketPath: sockPath,
			QUICAddr:   QUICAddrOff,
			OnSession:  echoControlSession,
		})
		if got := daemon.QUICAddr(); got != "" {
			t.Fatalf("QUICAddr() = %q, want empty when off", got)
		}

		conn, hello := dialQUICCapable(t, ctx, sockPath, true)
		defer conn.Close()
		if hello.QUIC != nil {
			t.Fatalf("ServerHello.QUIC = %+v, want nil when off", hello.QUIC)
		}
	})

	t.Run("DefaultFallsBackToEphemeralWhen9223Busy", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		blocker, err := net.ListenPacket("udp", DefaultQUICAddr)
		if err == nil {
			defer blocker.Close()
		}

		sockPath := filepath.Join(t.TempDir(), "fallback.sock")
		daemon := startQUICTestDaemon(t, ctx, DaemonConfig{
			SocketPath: sockPath,
			OnSession:  echoControlSession,
		})
		got := daemon.QUICAddr()
		if got == "" {
			t.Fatal("QUICAddr() = empty, want fallback UDP listener")
		}
		_, portStr, err := net.SplitHostPort(got)
		if err != nil {
			t.Fatalf("SplitHostPort(%q) error = %v", got, err)
		}
		port, err := strconv.Atoi(portStr)
		if err != nil || port <= 0 || port == 9223 {
			t.Fatalf("fallback QUIC port = %d, want ephemeral port != 9223", port)
		}
	})

	t.Run("ExplicitBusyAddrFails", func(t *testing.T) {
		blocker, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("ListenPacket() error = %v", err)
		}
		defer blocker.Close()

		daemon, err := NewDaemon(DaemonConfig{
			SocketPath: filepath.Join(t.TempDir(), "busy.sock"),
			QUICAddr:   blocker.LocalAddr().String(),
			OnSession:  echoControlSession,
		})
		if err != nil {
			t.Fatalf("NewDaemon() error = %v", err)
		}
		defer daemon.Close()

		if err := daemon.Run(t.Context()); err == nil {
			t.Fatal("Daemon.Run() with busy explicit --quic-addr succeeded, want error")
		}
	})
}

func TestCandidateUDPAddrsFromExplicitAndSSHConnection(t *testing.T) {
	explicitAddrs, explicitPort := collectQUICCandidateAddrs(&net.UDPAddr{
		IP:   net.IPv4(127, 0, 0, 1),
		Port: 45123,
	}, "10.0.0.1 54321 10.0.0.2 22")
	if explicitPort != 45123 || !slices.Equal(explicitAddrs, []string{"127.0.0.1:45123"}) {
		t.Fatalf("explicit addrs = (%v, %d), want ([127.0.0.1:45123], 45123)", explicitAddrs, explicitPort)
	}

	wildcardAddrs, wildcardPort := collectQUICCandidateAddrs(&net.UDPAddr{
		IP:   net.IPv4zero,
		Port: 9223,
	}, "203.0.113.5 51234 100.64.10.20 22")
	if wildcardPort != 9223 {
		t.Fatalf("wildcard port = %d, want 9223", wildcardPort)
	}
	if len(wildcardAddrs) == 0 || wildcardAddrs[0] != "100.64.10.20:9223" {
		t.Fatalf("wildcard addrs = %v, want SSH_CONNECTION server IP 100.64.10.20:9223 first", wildcardAddrs)
	}
	for _, a := range wildcardAddrs {
		host, _, _ := net.SplitHostPort(a)
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			t.Fatalf("wildcard candidates should not include loopback address %q", a)
		}
	}
}

func TestDaemonQUICAtomicHotUpgradeWithoutPreemption(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	var sessionStarts atomic.Int32
	keyFrameNotified := make(chan struct{}, 2)

	sockPath := filepath.Join(t.TempDir(), "upgrade.sock")
	startQUICTestDaemon(t, ctx, DaemonConfig{
		SocketPath: sockPath,
		QUICAddr:   "127.0.0.1:0",
		OnSession: func(sessCtx context.Context, vs *ViewingSession) error {
			sessionStarts.Add(1)
			go func() {
				for {
					select {
					case <-sessCtx.Done():
						return
					case <-vs.KeyFrameRequests:
						select {
						case keyFrameNotified <- struct{}{}:
						default:
						}
					}
				}
			}()
			return echoControlSession(sessCtx, vs)
		},
	})

	conn, hello := dialQUICCapable(t, ctx, sockPath, true)
	defer conn.Close()
	if hello.QUIC == nil || len(hello.QUIC.Addrs) == 0 || hello.QUIC.SPKISHA256 == "" || hello.QUIC.Token == "" {
		t.Fatalf("unexpected ServerHello.QUIC = %+v", hello.QUIC)
	}

	sshSess := transport.NewStreamSession(conn)
	defer sshSess.Close()

	// Verify SSH session works before upgrade.
	assertResizeEcho(t, ctx, sshSess, protocol.ResizeEvent{Width: 800, Height: 600})

	// Upgrade to QUIC on the SAME Viewing Session.
	pending, err := transport.DialQUIC(ctx, transport.QUICDialConfig{
		Addr:       hello.QUIC.Addrs[0],
		SPKISHA256: hello.QUIC.SPKISHA256,
		Token:      hello.QUIC.Token,
	})
	if err != nil {
		t.Fatalf("DialQUIC() error = %v", err)
	}
	quicSess, err := pending.Commit(ctx)
	if err != nil {
		t.Fatalf("Commit() error = %v", err)
	}
	defer quicSess.Close()

	// Host Daemon must trigger a fresh keyframe and close the old SSH leg gracefully.
	select {
	case <-keyFrameNotified:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for keyframe request on QUIC hot-upgrade")
	}
	assertSessionClosed(t, ctx, sshSess)

	// Same Viewing Session must continue working over QUIC without preemption.
	assertResizeEcho(t, ctx, quicSess, protocol.ResizeEvent{Width: 1024, Height: 768})
	if got := sessionStarts.Load(); got != 1 {
		t.Fatalf("OnSession invoked %d times across QUIC upgrade, want 1 (no preemption)", got)
	}
}

func TestDaemonQUICSecurityRejectionsPreserveSSHAndPhase1Compat(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "security.sock")
	startQUICTestDaemon(t, ctx, DaemonConfig{
		SocketPath:   sockPath,
		QUICAddr:     "127.0.0.1:0",
		QUICTokenTTL: 150 * time.Millisecond,
		OnSession:    echoControlSession,
	})

	// Phase 1 client (QUIC=false) gets no QUIC offer and runs cleanly over SSH.
	p1Conn, p1Hello := dialQUICCapable(t, ctx, sockPath, false)
	if p1Hello.QUIC != nil {
		_ = p1Conn.Close()
		t.Fatalf("Phase 1 client received QUIC bootstrap %+v, want nil", p1Hello.QUIC)
	}
	p1Sess := transport.NewStreamSession(p1Conn)
	assertResizeEcho(t, ctx, p1Sess, protocol.ResizeEvent{Width: 640, Height: 480})
	_ = p1Sess.Close()

	// Phase 2 client: bad token, wrong SPKI, and expired token must all be rejected while SSH stays alive.
	conn, hello := dialQUICCapable(t, ctx, sockPath, true)
	defer conn.Close()
	sshSess := transport.NewStreamSession(conn)
	defer sshSess.Close()

	if _, err := transport.DialQUIC(ctx, transport.QUICDialConfig{
		Addr:       hello.QUIC.Addrs[0],
		SPKISHA256: hello.QUIC.SPKISHA256,
		Token:      "wrong-token",
	}); err == nil {
		t.Fatal("DialQUIC(wrong token) succeeded, want error")
	}

	wrongPin := strings.Repeat("a", 64)
	if wrongPin == hello.QUIC.SPKISHA256 {
		wrongPin = strings.Repeat("b", 64)
	}
	if _, err := transport.DialQUIC(ctx, transport.QUICDialConfig{
		Addr:       hello.QUIC.Addrs[0],
		SPKISHA256: wrongPin,
		Token:      hello.QUIC.Token,
	}); err == nil {
		t.Fatal("DialQUIC(wrong SPKI) succeeded, want error")
	}

	// Wait for token TTL expiration and verify expired token is rejected.
	time.Sleep(220 * time.Millisecond)
	if _, err := transport.DialQUIC(ctx, transport.QUICDialConfig{
		Addr:       hello.QUIC.Addrs[0],
		SPKISHA256: hello.QUIC.SPKISHA256,
		Token:      hello.QUIC.Token,
	}); err == nil {
		t.Fatal("DialQUIC(expired token) succeeded, want error")
	}

	// Original SSH session must still be healthy after all rejected upgrade attempts.
	assertResizeEcho(t, ctx, sshSess, protocol.ResizeEvent{Width: 700, Height: 500})

	// Replay test on a separate daemon with generous TTL so valid first use cannot flake under load.
	replaySock := filepath.Join(t.TempDir(), "replay.sock")
	startQUICTestDaemon(t, ctx, DaemonConfig{
		SocketPath: replaySock,
		QUICAddr:   "127.0.0.1:0",
		OnSession:  echoControlSession,
	})
	conn2, hello2 := dialQUICCapable(t, ctx, replaySock, true)
	defer conn2.Close()
	sshSess2 := transport.NewStreamSession(conn2)
	defer sshSess2.Close()

	pending, err := transport.DialQUIC(ctx, transport.QUICDialConfig{
		Addr:       hello2.QUIC.Addrs[0],
		SPKISHA256: hello2.QUIC.SPKISHA256,
		Token:      hello2.QUIC.Token,
	})
	if err != nil {
		t.Fatalf("DialQUIC(first use) error = %v", err)
	}
	quicSess2, err := pending.Commit(ctx)
	if err != nil {
		t.Fatalf("Commit(first use) error = %v", err)
	}
	defer quicSess2.Close()

	if _, err := transport.DialQUIC(ctx, transport.QUICDialConfig{
		Addr:       hello2.QUIC.Addrs[0],
		SPKISHA256: hello2.QUIC.SPKISHA256,
		Token:      hello2.QUIC.Token,
	}); err == nil {
		t.Fatal("DialQUIC(replayed token) succeeded, want error")
	}
	assertResizeEcho(t, ctx, quicSess2, protocol.ResizeEvent{Width: 900, Height: 600})
}

func TestDaemonQUICUpgradeAndPLIEmitFreshKeyFrameOnStaticBrowserPage(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome + ffmpeg QUIC PLI test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	pageSrv := startSolidColorPage(t, "#20c840")
	sockPath := filepath.Join(t.TempDir(), "browser-quic.sock")
	startBrowserDaemon(t, ctx, DaemonConfig{
		SocketPath:    sockPath,
		CDPProxyAddr:  "127.0.0.1:0",
		QUICAddr:      "127.0.0.1:0",
		UserDataDir:   filepath.Join(t.TempDir(), "profile"),
		InitialURL:    pageSrv.URL,
		InitialWidth:  320,
		InitialHeight: 240,
		Codec:         media.CodecVP8,
	})

	conn, hello := dialQUICCapable(t, ctx, sockPath, true)
	defer conn.Close()
	if hello.QUIC == nil {
		t.Fatal("expected ServerHello.QUIC on real browser daemon")
	}

	sshSess := transport.NewStreamSession(conn)
	defer sshSess.Close()
	assertNonEmptyFocusedPage(t, ctx, sshSess)
	waitForGreenVideoFrame(t, ctx, sshSess, hello.Codec)

	// Hot-upgrade to QUIC on a completely static page -> must immediately emit a decodable green keyframe.
	pending, err := transport.DialQUIC(ctx, transport.QUICDialConfig{
		Addr:       hello.QUIC.Addrs[0],
		SPKISHA256: hello.QUIC.SPKISHA256,
		Token:      hello.QUIC.Token,
	})
	if err != nil {
		t.Fatalf("DialQUIC() error = %v", err)
	}
	quicSess, err := pending.Commit(ctx)
	if err != nil {
		t.Fatalf("Commit() error = %v", err)
	}
	defer quicSess.Close()

	assertSessionDrainsToClose(t, ctx, sshSess)
	waitForGreenVideoFrame(t, ctx, quicSess, hello.Codec)

	// Wait past the recent-keyframe in-flight PLI suppression window before sending an explicit PLI.
	time.Sleep(200 * time.Millisecond)

	// Send explicit PLI (request_keyframe) on static page -> must emit another keyframe.
	mustSendControl(t, ctx, quicSess, protocol.ControlMessage{
		Type:            protocol.MessageTypeRequestKeyFrame,
		RequestKeyFrame: &protocol.KeyFrameRequest{Reason: "test_pli"},
	})
	readCtx, readCancel := context.WithTimeout(ctx, 5*time.Second)
	defer readCancel()
	pkt, err := quicSess.RecvVideo(readCtx)
	if err != nil {
		t.Fatalf("RecvVideo() after PLI error = %v", err)
	}
	if !pkt.KeyFrame {
		t.Fatalf("expected keyframe after PLI, got KeyFrame=false")
	}
}

func startQUICTestDaemon(t *testing.T, ctx context.Context, cfg DaemonConfig) *Daemon {
	t.Helper()
	daemon, err := NewDaemon(cfg)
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
	waitReady(t, daemon.Ready(), done)
	return daemon
}

func dialQUICCapable(t *testing.T, ctx context.Context, sockPath string, wantQUIC bool) (net.Conn, protocol.ServerHello) {
	t.Helper()
	conn, err := DialSocket(ctx, sockPath)
	if err != nil {
		t.Fatalf("DialSocket() error = %v", err)
	}
	hello, err := transport.ClientHandshake(ctx, conn, protocol.ClientHello{
		Version: protocol.Version,
		Codecs:  []string{"h264", "vp8"},
		QUIC:    wantQUIC,
	})
	if err != nil {
		_ = conn.Close()
		t.Fatalf("ClientHandshake() error = %v", err)
	}
	return conn, hello
}

func echoControlSession(ctx context.Context, vs *ViewingSession) error {
	for {
		msg, err := vs.Session.RecvControl(ctx)
		if err != nil {
			return err
		}
		if err := vs.Session.SendControl(ctx, msg); err != nil {
			return err
		}
	}
}

func assertSessionDrainsToClose(t *testing.T, ctx context.Context, sess transport.Session) {
	t.Helper()
	readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for {
		msg, err := sess.RecvControl(readCtx)
		if err != nil {
			return
		}
		if msg.Type == protocol.MessageTypeSessionPreempted {
			t.Fatal("unexpected session_preempted on non-preempted session")
		}
	}
}

func TestDaemonPreemptionOverQUICSendsSessionPreempted(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "quic-preempt.sock")
	startQUICTestDaemon(t, ctx, DaemonConfig{
		SocketPath: sockPath,
		QUICAddr:   "127.0.0.1:0",
		OnSession:  echoControlSession,
	})

	conn1, hello1 := dialQUICCapable(t, ctx, sockPath, true)
	defer conn1.Close()
	sshSess1 := transport.NewStreamSession(conn1)
	defer sshSess1.Close()

	pending, err := transport.DialQUIC(ctx, transport.QUICDialConfig{
		Addr:       hello1.QUIC.Addrs[0],
		SPKISHA256: hello1.QUIC.SPKISHA256,
		Token:      hello1.QUIC.Token,
	})
	if err != nil {
		t.Fatalf("DialQUIC() error = %v", err)
	}
	quicSess1, err := pending.Commit(ctx)
	if err != nil {
		t.Fatalf("Commit() error = %v", err)
	}
	defer quicSess1.Close()

	assertSessionClosed(t, ctx, sshSess1)
	assertResizeEcho(t, ctx, quicSess1, protocol.ResizeEvent{Width: 800, Height: 600})

	// Second viewer preempts the QUIC-upgraded first viewer.
	conn2, _ := dialQUICCapable(t, ctx, sockPath, false)
	defer conn2.Close()
	sess2 := transport.NewStreamSession(conn2)
	defer sess2.Close()

	assertSessionPreempted(t, ctx, quicSess1)
	assertResizeEcho(t, ctx, sess2, protocol.ResizeEvent{Width: 1024, Height: 768})
}

func TestDaemonQUICBootstrapPrefersClientHelloSSHConnectionOverStaleDaemonEnv(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	// Simulate a detached daemon started with a stale SSH_CONNECTION.
	t.Setenv("SSH_CONNECTION", "192.0.2.1 50000 192.0.2.99 22")

	sockPath := filepath.Join(t.TempDir(), "ssh-override.sock")
	startQUICTestDaemon(t, ctx, DaemonConfig{
		SocketPath: sockPath,
		QUICAddr:   ":0",
		OnSession:  echoControlSession,
	})

	conn, err := DialSocket(ctx, sockPath)
	if err != nil {
		t.Fatalf("DialSocket() error = %v", err)
	}
	defer conn.Close()

	hello, err := transport.ClientHandshake(ctx, conn, protocol.ClientHello{
		Version:       protocol.Version,
		Codecs:        []string{"h264"},
		QUIC:          true,
		SSHConnection: "198.51.100.1 60000 198.51.100.42 22",
	})
	if err != nil {
		t.Fatalf("ClientHandshake() error = %v", err)
	}
	if hello.QUIC == nil || len(hello.QUIC.Addrs) == 0 {
		t.Fatalf("ServerHello.QUIC = %+v, want candidate addrs", hello.QUIC)
	}
	host, _, err := net.SplitHostPort(hello.QUIC.Addrs[0])
	if err != nil || host != "198.51.100.42" {
		t.Fatalf("ServerHello.QUIC.Addrs = %v, want active SSH server IP 198.51.100.42 first (overriding stale 192.0.2.99)", hello.QUIC.Addrs)
	}
}
