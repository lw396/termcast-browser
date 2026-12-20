package transport

import (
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
	"time"

	"github.com/quic-go/quic-go"
)

const (
	QUICALPN = "termcast-browser/1"

	frameTypeQUICAuth       byte = 5
	frameTypeQUICAuthAck    byte = 6
	frameTypeQUICAuthCommit byte = 7
	frameTypeQUICAuthDone   byte = 8

	quicErrAuthFailed      quic.ApplicationErrorCode = 0x100
	quicErrSessionClosed   quic.ApplicationErrorCode = 0x101
	quicErrVideoSuperseded quic.StreamErrorCode      = 0x200

	quicMaxIncomingUniStreams = 1024
	quicMaxIncomingStreams    = 16
	quicKeepAlivePeriod       = 5 * time.Second
	quicMaxIdleTimeout        = 30 * time.Second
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
			_ = sess.Close()
			return err
		}
	}
	return nil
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
