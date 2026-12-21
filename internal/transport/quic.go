package transport

import (
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/quic-go/quic-go"
)

const (
	QUICALPN = "termcast-browser/1"

	quicErrAuthFailed      quic.ApplicationErrorCode = 0x100
	quicErrSessionClosed   quic.ApplicationErrorCode = 0x101
	quicErrVideoSuperseded quic.StreamErrorCode      = 0x200

	quicMaxIncomingUniStreams = 1024
	quicMaxIncomingStreams    = 16
	quicKeepAlivePeriod       = 5 * time.Second
	quicMaxIdleTimeout        = 30 * time.Second
	quicInitialPacketSize     = 1200
	defaultQUICDialTimeout    = 300 * time.Millisecond
	quicCommitTimeout         = 2 * time.Second
)

type QUICCertificate struct {
	TLSCert    tls.Certificate
	SPKISHA256 string
}

type QUICDialConfig struct {
	Addr       string
	SPKISHA256 string
	Token      string
	QUICConfig *quic.Config
}

type PendingQUICDial struct {
	conn       *quic.Conn
	ctrlStream *quic.Stream
}

type quicAuthReq struct {
	Token string `json:"token"`
}

type quicAuthAck struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

func DefaultQUICConfig() *quic.Config {
	return &quic.Config{
		MaxIncomingUniStreams: quicMaxIncomingUniStreams,
		MaxIncomingStreams:    quicMaxIncomingStreams,
		KeepAlivePeriod:       quicKeepAlivePeriod,
		MaxIdleTimeout:        quicMaxIdleTimeout,
		// Start at RFC 9000's 1200-byte UDP floor so handshake packets fit through
		// 1280-MTU tunnels (e.g. Tailscale/WireGuard Subnet Routers behind 1500-MTU LAN NICs);
		// DPLPMTUD then probes up to the actual path MTU after handshake.
		InitialPacketSize: quicInitialPacketSize,
	}
}

func GenerateQUICCertificate() (QUICCertificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return QUICCertificate{}, fmt.Errorf("generate quic key: %w", err)
	}

	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return QUICCertificate{}, fmt.Errorf("generate quic cert serial: %w", err)
	}

	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "termcast-browser"},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.Add(365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return QUICCertificate{}, fmt.Errorf("create quic cert: %w", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return QUICCertificate{}, fmt.Errorf("parse quic cert: %w", err)
	}

	spkiSum := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
	return QUICCertificate{
		TLSCert: tls.Certificate{
			Certificate: [][]byte{der},
			PrivateKey:  key,
			Leaf:        leaf,
		},
		SPKISHA256: hex.EncodeToString(spkiSum[:]),
	}, nil
}

func ServerQUICTLSConfig(cert tls.Certificate) *tls.Config {
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{QUICALPN},
		MinVersion:   tls.VersionTLS13,
	}
}

func ClientQUICTLSConfig(expectedSPKISHA256 string) (*tls.Config, error) {
	wantPin, err := hex.DecodeString(expectedSPKISHA256)
	if err != nil || len(wantPin) != sha256.Size {
		return nil, errors.New("transport: invalid quic SPKI SHA-256 pin")
	}

	return &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{QUICALPN},
		MinVersion:         tls.VersionTLS13,
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			if len(rawCerts) == 0 {
				return errors.New("transport: missing quic peer certificate")
			}
			cert, err := x509.ParseCertificate(rawCerts[0])
			if err != nil {
				return fmt.Errorf("transport: parse quic peer certificate: %w", err)
			}
			gotPin := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
			if subtle.ConstantTimeCompare(gotPin[:], wantPin) != 1 {
				return errors.New("transport: quic peer SPKI fingerprint mismatch")
			}
			return nil
		},
	}, nil
}

func DialQUIC(ctx context.Context, cfg QUICDialConfig) (*PendingQUICDial, error) {
	tlsConf, err := ClientQUICTLSConfig(cfg.SPKISHA256)
	if err != nil {
		return nil, err
	}
	quicCfg := cfg.QUICConfig
	if quicCfg == nil {
		quicCfg = DefaultQUICConfig()
	}

	conn, err := quic.DialAddr(ctx, cfg.Addr, tlsConf, quicCfg)
	if err != nil {
		return nil, err
	}

	ctrlStream, err := conn.OpenStreamSync(ctx)
	if err != nil {
		_ = conn.CloseWithError(quicErrAuthFailed, "open control stream")
		return nil, err
	}

	if err := clientQUICAuth(ctx, ctrlStream, cfg.Token); err != nil {
		_ = conn.CloseWithError(quicErrAuthFailed, "auth failed")
		return nil, err
	}
	return &PendingQUICDial{conn: conn, ctrlStream: ctrlStream}, nil
}

func (p *PendingQUICDial) Commit(ctx context.Context) (*QUICSession, error) {
	defer watchHandshakeDeadline(ctx, p.ctrlStream)()

	if err := writeRawFrame(p.ctrlStream, rawFrame{kind: frameTypeQUICAuthCommit}); err != nil {
		p.Abort()
		return nil, fmt.Errorf("write quic commit: %w", err)
	}
	frame, err := readRawFrame(p.ctrlStream)
	if err != nil {
		p.Abort()
		return nil, fmt.Errorf("read quic commit ack: %w", err)
	}
	if frame.kind != frameTypeQUICAuthDone {
		p.Abort()
		return nil, fmt.Errorf("unexpected quic commit frame type %d", frame.kind)
	}
	return NewQUICSession(p.conn, p.ctrlStream), nil
}

func (p *PendingQUICDial) Abort() {
	if p == nil || p.conn == nil {
		return
	}
	_ = p.conn.CloseWithError(quicErrSessionClosed, "aborted")
}

type QUICUpgradeHooks struct {
	BeforeCommit func() error
	Commit       func(*QUICSession) error
	Abort        func()
}

func AcceptQUICAuth(
	ctx context.Context,
	conn *quic.Conn,
	validate func(token string) (QUICUpgradeHooks, error),
) error {
	ctrlStream, err := conn.AcceptStream(ctx)
	if err != nil {
		_ = conn.CloseWithError(quicErrAuthFailed, "accept control stream")
		return err
	}

	hooks, err := serverQUICAuth(ctx, ctrlStream, validate)
	if err != nil {
		_ = conn.CloseWithError(quicErrAuthFailed, err.Error())
		return err
	}

	sess := NewQUICSession(conn, ctrlStream)
	if hooks.Commit != nil {
		if err := hooks.Commit(sess); err != nil {
			if hooks.Abort != nil {
				hooks.Abort()
			}
			_ = sess.Close()
			return err
		}
	}
	return nil
}

type QUICUpgradeConfig struct {
	Session      *SwitchableSession
	Offer        *protocol.QUICBootstrap
	DialTimeout  time.Duration
	ResolveAddrs func(ctx context.Context) []string
	OnUpgraded   func()
}

func UpgradeSessionToQUIC(ctx context.Context, cfg QUICUpgradeConfig) {
	if cfg.Session == nil || cfg.Offer == nil {
		return
	}
	if cfg.Offer.SPKISHA256 == "" || cfg.Offer.Token == "" {
		return
	}

	timeout := cmp.Or(cfg.DialTimeout, defaultQUICDialTimeout)
	winner := raceQUICCandidates(ctx, cfg.Offer, cfg.ResolveAddrs, timeout)
	if winner == nil {
		return
	}

	pending, err := cfg.Session.BeginUpgrade()
	if err != nil {
		winner.Abort()
		return
	}

	commitCtx, commitCancel := context.WithTimeout(ctx, quicCommitTimeout)
	quicSess, err := winner.Commit(commitCtx)
	commitCancel()
	if err != nil {
		pending.Abort()
		return
	}

	if err := pending.Commit(quicSess); err == nil && cfg.OnUpgraded != nil {
		cfg.OnUpgraded()
	}
}

func raceQUICCandidates(
	ctx context.Context,
	offer *protocol.QUICBootstrap,
	resolveAddrs func(context.Context) []string,
	timeout time.Duration,
) *PendingQUICDial {
	raceCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	racer := &quicCandidateRacer{
		offer:    offer,
		seen:     make(map[string]struct{}),
		winnerCh: make(chan *PendingQUICDial, 1),
	}
	for _, addr := range offer.Addrs {
		racer.spawn(raceCtx, addr)
	}
	if resolveAddrs != nil {
		racer.wg.Go(func() {
			for _, addr := range resolveAddrs(raceCtx) {
				racer.spawn(raceCtx, addr)
			}
		})
	}
	return racer.awaitWinner(raceCtx, cancel)
}

type quicCandidateRacer struct {
	offer    *protocol.QUICBootstrap
	seenMu   sync.Mutex
	seen     map[string]struct{}
	winnerCh chan *PendingQUICDial
	wg       sync.WaitGroup
}

func (r *quicCandidateRacer) spawn(ctx context.Context, addr string) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return
	}
	r.seenMu.Lock()
	if _, dup := r.seen[addr]; dup {
		r.seenMu.Unlock()
		return
	}
	r.seen[addr] = struct{}{}
	r.seenMu.Unlock()

	r.wg.Go(func() {
		pending, err := DialQUIC(ctx, QUICDialConfig{
			Addr:       addr,
			SPKISHA256: r.offer.SPKISHA256,
			Token:      r.offer.Token,
		})
		if err != nil {
			return
		}
		select {
		case r.winnerCh <- pending:
		default:
			pending.Abort()
		}
	})
}

func (r *quicCandidateRacer) awaitWinner(raceCtx context.Context, cancel context.CancelFunc) *PendingQUICDial {
	allDone := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(allDone)
	}()

	var winner *PendingQUICDial
	select {
	case winner = <-r.winnerCh:
		cancel()
	case <-allDone:
	case <-raceCtx.Done():
	}

	<-allDone
	select {
	case extra := <-r.winnerCh:
		if winner == nil {
			return extra
		}
		extra.Abort()
	default:
	}
	return winner
}

func clientQUICAuth(ctx context.Context, stream *quic.Stream, token string) error {
	defer watchHandshakeDeadline(ctx, stream)()

	payload, err := json.Marshal(quicAuthReq{Token: token})
	if err != nil {
		return fmt.Errorf("marshal quic auth: %w", err)
	}
	if err := writeRawFrame(stream, rawFrame{kind: frameTypeQUICAuth, payload: payload}); err != nil {
		return fmt.Errorf("write quic auth: %w", err)
	}

	frame, err := readRawFrame(stream)
	if err != nil {
		return fmt.Errorf("read quic auth ack: %w", err)
	}
	if frame.kind != frameTypeQUICAuthAck {
		return fmt.Errorf("unexpected quic auth frame type %d", frame.kind)
	}

	var ack quicAuthAck
	if err := json.Unmarshal(frame.payload, &ack); err != nil {
		return fmt.Errorf("unmarshal quic auth ack: %w", err)
	}
	if !ack.OK {
		return errors.New(ack.Error)
	}
	return nil
}

func serverQUICAuth(
	ctx context.Context,
	stream *quic.Stream,
	validate func(token string) (QUICUpgradeHooks, error),
) (QUICUpgradeHooks, error) {
	defer watchHandshakeDeadline(ctx, stream)()

	frame, err := readRawFrame(stream)
	if err != nil {
		return QUICUpgradeHooks{}, fmt.Errorf("read quic auth: %w", err)
	}
	if frame.kind != frameTypeQUICAuth {
		return QUICUpgradeHooks{}, fmt.Errorf("unexpected quic auth frame type %d", frame.kind)
	}

	var req quicAuthReq
	if err := json.Unmarshal(frame.payload, &req); err != nil {
		return QUICUpgradeHooks{}, fmt.Errorf("unmarshal quic auth: %w", err)
	}

	hooks, err := validate(req.Token)
	if err != nil {
		_ = writeQUICAuthAck(stream, quicAuthAck{OK: false, Error: err.Error()})
		return QUICUpgradeHooks{}, err
	}
	if err := writeQUICAuthAck(stream, quicAuthAck{OK: true}); err != nil {
		return QUICUpgradeHooks{}, fmt.Errorf("write quic auth ack: %w", err)
	}

	commitFrame, err := readRawFrame(stream)
	if err != nil {
		return QUICUpgradeHooks{}, fmt.Errorf("read quic commit: %w", err)
	}
	if commitFrame.kind != frameTypeQUICAuthCommit {
		return QUICUpgradeHooks{}, fmt.Errorf("unexpected quic commit frame type %d", commitFrame.kind)
	}
	if hooks.BeforeCommit != nil {
		if err := hooks.BeforeCommit(); err != nil {
			return QUICUpgradeHooks{}, err
		}
	}
	if err := writeRawFrame(stream, rawFrame{kind: frameTypeQUICAuthDone}); err != nil {
		if hooks.Abort != nil {
			hooks.Abort()
		}
		return QUICUpgradeHooks{}, fmt.Errorf("write quic done: %w", err)
	}
	return hooks, nil
}

func writeQUICAuthAck(stream *quic.Stream, ack quicAuthAck) error {
	payload, err := json.Marshal(ack)
	if err != nil {
		return err
	}
	return writeRawFrame(stream, rawFrame{kind: frameTypeQUICAuthAck, payload: payload})
}
