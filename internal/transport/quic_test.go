package transport

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/quic-go/quic-go"
)

func TestQUICCertificateAndSPKIPinning(t *testing.T) {
	cert, err := GenerateQUICCertificate()
	if err != nil {
		t.Fatalf("GenerateQUICCertificate() error = %v", err)
	}
	if len(cert.SPKISHA256) != 64 {
		t.Fatalf("SPKISHA256 len = %d (%q), want 64 hex chars", len(cert.SPKISHA256), cert.SPKISHA256)
	}

	listener, addr := listenTestQUIC(t, cert)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	// Accept loop that validates token "good-token".
	srvErr := make(chan error, 2)
	go func() {
		for {
			conn, err := listener.Accept(ctx)
			if err != nil {
				return
			}
			go func() {
				srvErr <- AcceptQUICAuth(ctx, conn, func(token string) (QUICUpgradeHooks, error) {
					if token != "good-token" {
						return QUICUpgradeHooks{}, errors.New("invalid token")
					}
					return QUICUpgradeHooks{
						Commit: func(sess *QUICSession) error {
							defer sess.Close()
							for {
								msg, err := sess.RecvControl(ctx)
								if err != nil {
									return nil
								}
								if err := sess.SendControl(ctx, msg); err != nil {
									return err
								}
							}
						},
					}, nil
				})
			}()
		}
	}()

	// 1. Mismatched SPKI must fail TLS handshake before auth.
	wrongPin := strings.Repeat("0", 64)
	if wrongPin == cert.SPKISHA256 {
		wrongPin = strings.Repeat("1", 64)
	}
	if _, err := DialQUIC(ctx, QUICDialConfig{
		Addr:       addr,
		SPKISHA256: wrongPin,
		Token:      "good-token",
	}); err == nil {
		t.Fatal("DialQUIC(wrong SPKI) succeeded, want TLS pin error")
	}

	// 2. Valid SPKI + wrong token must be rejected by server.
	if _, err := DialQUIC(ctx, QUICDialConfig{
		Addr:       addr,
		SPKISHA256: cert.SPKISHA256,
		Token:      "bad-token",
	}); err == nil {
		t.Fatal("DialQUIC(bad token) succeeded, want auth rejection")
	}

	// 3. Valid SPKI + valid token commits and exchanges control messages.
	pending, err := DialQUIC(ctx, QUICDialConfig{
		Addr:       addr,
		SPKISHA256: cert.SPKISHA256,
		Token:      "good-token",
	})
	if err != nil {
		t.Fatalf("DialQUIC(valid) error = %v", err)
	}
	sess, err := pending.Commit(ctx)
	if err != nil {
		t.Fatalf("Commit() error = %v", err)
	}
	defer sess.Close()

	want := protocol.ControlMessage{
		Type:   protocol.MessageTypeResize,
		Resize: &protocol.ResizeEvent{Width: 1280, Height: 720},
	}
	if err := sess.SendControl(ctx, want); err != nil {
		t.Fatalf("SendControl() error = %v", err)
	}
	got, err := sess.RecvControl(ctx)
	if err != nil || got.Resize == nil || got.Resize.Width != 1280 || got.Resize.Height != 720 {
		t.Fatalf("RecvControl() = (%+v, %v), want 1280x720", got, err)
	}
}

func TestQUICAuthAbortDoesNotInvokeServerCommit(t *testing.T) {
	cert, err := GenerateQUICCertificate()
	if err != nil {
		t.Fatalf("GenerateQUICCertificate() error = %v", err)
	}
	listener, addr := listenTestQUIC(t, cert)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	committed := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		conn, err := listener.Accept(ctx)
		if err != nil {
			done <- err
			return
		}
		done <- AcceptQUICAuth(ctx, conn, func(token string) (QUICUpgradeHooks, error) {
			return QUICUpgradeHooks{
				Commit: func(*QUICSession) error {
					committed <- struct{}{}
					return nil
				},
			}, nil
		})
	}()

	pending, err := DialQUIC(ctx, QUICDialConfig{
		Addr:       addr,
		SPKISHA256: cert.SPKISHA256,
		Token:      "tok",
	})
	if err != nil {
		t.Fatalf("DialQUIC() error = %v", err)
	}
	pending.Abort()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("AcceptQUICAuth() returned nil after client abort, want error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for AcceptQUICAuth to observe abort")
	}

	select {
	case <-committed:
		t.Fatal("server commit callback ran despite client abort")
	default:
	}
}

func TestUpgradeSessionToQUICInvokesOnUpgradedCallback(t *testing.T) {
	cert, err := GenerateQUICCertificate()
	if err != nil {
		t.Fatalf("GenerateQUICCertificate() error = %v", err)
	}
	listener, addr := listenTestQUIC(t, cert)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	go func() {
		for {
			conn, err := listener.Accept(ctx)
			if err != nil {
				return
			}
			go func() {
				_ = AcceptQUICAuth(ctx, conn, func(token string) (QUICUpgradeHooks, error) {
					if token != "valid-tok" {
						return QUICUpgradeHooks{}, errors.New("bad token")
					}
					return QUICUpgradeHooks{
						Commit: func(sess *QUICSession) error {
							<-ctx.Done()
							_ = sess.Close()
							return nil
						},
					}, nil
				})
			}()
		}
	}()

	c1, c2 := net.Pipe()
	t.Cleanup(func() { _ = c1.Close(); _ = c2.Close() })
	sw := NewSwitchableSession(NewStreamSession(c1))
	t.Cleanup(func() { _ = sw.Close() })

	var failCalls int
	UpgradeSessionToQUIC(ctx, QUICUpgradeConfig{
		Session:     sw,
		Offer:       &protocol.QUICBootstrap{Addrs: []string{addr}, SPKISHA256: cert.SPKISHA256, Token: "wrong-tok"},
		DialTimeout: 200 * time.Millisecond,
		OnUpgraded:  func() { failCalls++ },
	})
	if failCalls != 0 {
		t.Fatalf("OnUpgraded called %d times on failed auth, want 0", failCalls)
	}

	var okCalls int
	UpgradeSessionToQUIC(ctx, QUICUpgradeConfig{
		Session:     sw,
		Offer:       &protocol.QUICBootstrap{Addrs: []string{addr}, SPKISHA256: cert.SPKISHA256, Token: "valid-tok"},
		DialTimeout: 500 * time.Millisecond,
		OnUpgraded:  func() { okCalls++ },
	})
	if okCalls != 1 {
		t.Fatalf("OnUpgraded called %d times on commit, want 1", okCalls)
	}
}

func listenTestQUIC(t *testing.T, cert QUICCertificate) (*quic.Listener, string) {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("ListenUDP() error = %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })

	listener, err := quic.Listen(pc, ServerQUICTLSConfig(cert.TLSCert), DefaultQUICConfig())
	if err != nil {
		t.Fatalf("quic.Listen() error = %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener, pc.LocalAddr().String()
}

type mtuCappedPacketConn struct {
	net.PacketConn
	maxUDPPayload int
}

func (c *mtuCappedPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if len(p) > c.maxUDPPayload {
		// Simulate an intermediate router (e.g. Tailscale Subnet Router with MTU 1280)
		// silently dropping oversized DF packets after the local 1500-MTU NIC accepts them.
		return len(p), nil
	}
	return c.PacketConn.WriteTo(p, addr)
}

func TestQUICHandshakeSucceedsOver1280ByteMTUPath(t *testing.T) {
	if got := DefaultQUICConfig().InitialPacketSize; got != 1200 {
		t.Fatalf("DefaultQUICConfig().InitialPacketSize = %d, want 1200 (RFC 9000 minimum for 1280-MTU tunnels)", got)
	}

	cert, err := GenerateQUICCertificate()
	if err != nil {
		t.Fatalf("GenerateQUICCertificate() error = %v", err)
	}
	rawPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("ListenUDP() error = %v", err)
	}
	t.Cleanup(func() { _ = rawPC.Close() })

	// 1280-byte IPv4 tunnel MTU minus 20-byte IPv4 header and 8-byte UDP header = 1252-byte max UDP payload.
	cappedPC := &mtuCappedPacketConn{PacketConn: rawPC, maxUDPPayload: 1252}
	listener, err := quic.Listen(cappedPC, ServerQUICTLSConfig(cert.TLSCert), DefaultQUICConfig())
	if err != nil {
		t.Fatalf("quic.Listen() error = %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	go func() {
		conn, acceptErr := listener.Accept(ctx)
		if acceptErr != nil {
			return
		}
		_ = AcceptQUICAuth(ctx, conn, func(token string) (QUICUpgradeHooks, error) {
			if token != "mtu-tok" {
				return QUICUpgradeHooks{}, errors.New("bad token")
			}
			return QUICUpgradeHooks{
				Commit: func(sess *QUICSession) error {
					<-ctx.Done()
					_ = sess.Close()
					return nil
				},
			}, nil
		})
	}()

	pending, err := DialQUIC(ctx, QUICDialConfig{
		Addr:       rawPC.LocalAddr().String(),
		SPKISHA256: cert.SPKISHA256,
		Token:      "mtu-tok",
	})
	if err != nil {
		t.Fatalf("DialQUIC() over 1280-MTU path failed: %v", err)
	}
	sess, err := pending.Commit(ctx)
	if err != nil {
		t.Fatalf("Commit() over 1280-MTU path failed: %v", err)
	}
	_ = sess.Close()
}
