package serve

import (
	"cmp"
	"context"
	"fmt"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/transport"
)

const (
	DefaultCDPProxyAddr = "127.0.0.1:9222"
	DefaultQUICPort     = 0
	handshakeTimeout    = 10 * time.Second
)

type ViewingSession struct {
	ClientHello protocol.ClientHello
	ServerHello protocol.ServerHello
	Session     transport.Session
}

type ViewingSessionHandler func(ctx context.Context, vs *ViewingSession) error

type DaemonConfig struct {
	SocketPath     string
	CDPProxyAddr   string
	ExternalCDPURL string
	UserDataDir    string
	ChromeBin      string
	QUICListenAddr string
	QUICPort       int
	Codec          media.Codec
	OnSession      ViewingSessionHandler
}

type activeSession struct {
	session transport.Session
	cancel  context.CancelFunc
	done    chan struct{}
}

func (a *activeSession) stop() {
	a.cancel()
	_ = a.session.Close()
	<-a.done
}

type Daemon struct {
	cfg     DaemonConfig
	browser *chrome.Process
	proxy   *chrome.Proxy
	ipc     *IPCServer
	quic    *transport.QUICServer

	mu     sync.Mutex
	active *activeSession
}

func NewDaemon(cfg DaemonConfig) (*Daemon, error) {
	cfg.SocketPath = cmp.Or(cfg.SocketPath, DefaultSocketPath())
	cfg.CDPProxyAddr = cmp.Or(cfg.CDPProxyAddr, DefaultCDPProxyAddr)
	cfg.UserDataDir = cmp.Or(cfg.UserDataDir, DefaultProfileDir())
	cfg.Codec = cmp.Or(cfg.Codec, media.CodecH264)

	d := &Daemon{
		cfg: cfg,
		proxy: chrome.NewProxy(chrome.ProxyConfig{
			ListenAddr:   cfg.CDPProxyAddr,
			UpstreamAddr: cfg.ExternalCDPURL,
			DefaultSpace: "agent",
		}),
		ipc: NewIPCServer(cfg.SocketPath),
	}

	if cfg.ExternalCDPURL == "" {
		d.browser = chrome.NewProcess(chrome.ProcessConfig{
			Binary:      cfg.ChromeBin,
			UserDataDir: cfg.UserDataDir,
		})
	}

	if cfg.QUICPort > 0 {
		q, err := transport.NewQUICServer(transport.QUICServerConfig{
			ListenAddr: cfg.QUICListenAddr,
			UDPPort:    cfg.QUICPort,
		})
		if err != nil {
			return nil, err
		}
		d.quic = q
	}

	return d, nil
}

func (d *Daemon) Ready() <-chan struct{} {
	return d.ipc.Ready()
}

func (d *Daemon) Run(ctx context.Context) error {
	defer d.closeActiveSession()
	return d.ipc.Serve(ctx, d.handleConnection)
}

func (d *Daemon) Close() error {
	d.closeActiveSession()
	return d.ipc.Close()
}

func (d *Daemon) handleConnection(ctx context.Context, conn net.Conn) error {
	handshakeCtx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	res, err := transport.ServerHandshake(handshakeCtx, conn, d.negotiateHello)
	cancel()
	if err != nil {
		return nil
	}

	sess := transport.NewStreamSession(conn, conn, conn)
	d.runViewingSession(ctx, res, sess)
	return nil
}

func (d *Daemon) negotiateHello(ch protocol.ClientHello) protocol.ServerHello {
	if ch.Version != protocol.Version {
		return protocol.ServerHello{
			Version: protocol.Version,
			Error:   fmt.Sprintf("unsupported protocol version %d (server supports %d)", ch.Version, protocol.Version),
		}
	}

	return protocol.ServerHello{
		Version: protocol.Version,
		Codec:   d.selectCodec(ch.Codecs),
	}
}

func (d *Daemon) selectCodec(requested []string) string {
	supported := []string{string(media.CodecH264), string(media.CodecVP8)}
	for _, codec := range requested {
		if slices.Contains(supported, codec) {
			return codec
		}
	}
	return string(d.cfg.Codec)
}

func (d *Daemon) runViewingSession(ctx context.Context, res transport.HandshakeResult, sess transport.Session) {
	sessCtx, cancel := context.WithCancel(ctx)
	current := &activeSession{
		session: sess,
		cancel:  cancel,
		done:    make(chan struct{}),
	}

	prev := d.swapActive(current)
	defer func() {
		cancel()
		_ = sess.Close()
		d.clearActive(current)
		close(current.done)
	}()

	if prev != nil {
		prev.stop()
	}
	if sessCtx.Err() != nil {
		return
	}

	vs := &ViewingSession{
		ClientHello: res.Client,
		ServerHello: res.Server,
		Session:     sess,
	}
	handler := d.cfg.OnSession
	if handler == nil {
		handler = defaultViewingSessionLoop
	}
	_ = handler(sessCtx, vs)
}

func (d *Daemon) swapActive(next *activeSession) *activeSession {
	d.mu.Lock()
	prev := d.active
	d.active = next
	d.mu.Unlock()
	return prev
}

func (d *Daemon) clearActive(target *activeSession) {
	d.mu.Lock()
	if d.active == target {
		d.active = nil
	}
	d.mu.Unlock()
}

func (d *Daemon) closeActiveSession() {
	prev := d.swapActive(nil)
	if prev == nil {
		return
	}
	prev.stop()
}

func defaultViewingSessionLoop(ctx context.Context, vs *ViewingSession) error {
	initial := protocol.ControlMessage{
		Type:           protocol.MessageTypeWorkspaceState,
		WorkspaceState: &protocol.WorkspaceState{},
	}
	if err := vs.Session.SendControl(ctx, initial); err != nil {
		return err
	}

	for {
		if _, err := vs.Session.RecvControl(ctx); err != nil {
			return err
		}
	}
}

func RunDaemon(ctx context.Context, cfg DaemonConfig) error {
	daemon, err := NewDaemon(cfg)
	if err != nil {
		return err
	}
	defer daemon.Close()
	return daemon.Run(ctx)
}
