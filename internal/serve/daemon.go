package serve

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/transport"
)

const (
	DefaultCDPProxyAddr = chrome.DefaultProxyListenAddr
	handshakeTimeout    = 10 * time.Second
	browserRetryDelay   = 150 * time.Millisecond
)

var errBrowserDisconnected = errors.New("serve: browser disconnected")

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
	FFmpegBin      string
	InitialURL     string
	InitialWidth   int
	InitialHeight  int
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

	mu                sync.Mutex
	active            *activeSession
	lastFocusedPageID string
}

func NewDaemon(cfg DaemonConfig) (*Daemon, error) {
	cfg.SocketPath = cmp.Or(cfg.SocketPath, DefaultSocketPath())
	cfg.CDPProxyAddr = cmp.Or(cfg.CDPProxyAddr, DefaultCDPProxyAddr)
	cfg.UserDataDir = cmp.Or(cfg.UserDataDir, DefaultProfileDir())
	cfg.Codec = cmp.Or(cfg.Codec, media.DefaultCodec)
	if !media.IsSupportedCodec(cfg.Codec) {
		return nil, fmt.Errorf("serve: unsupported codec %q", cfg.Codec)
	}

	d := &Daemon{
		cfg: cfg,
		ipc: NewIPCServer(cfg.SocketPath),
	}

	if cfg.OnSession == nil {
		d.proxy = chrome.NewProxy(chrome.ProxyConfig{
			ListenAddr:   cfg.CDPProxyAddr,
			UpstreamAddr: cfg.ExternalCDPURL,
		})
		d.browser = chrome.NewProcess(chrome.ProcessConfig{
			Binary:         cfg.ChromeBin,
			ExternalCDPURL: cfg.ExternalCDPURL,
			UserDataDir:    cfg.UserDataDir,
			InitialURL:     cfg.InitialURL,
			InitialWidth:   cfg.InitialWidth,
			InitialHeight:  cfg.InitialHeight,
		})
	}

	return d, nil
}

func (d *Daemon) Ready() <-chan struct{} {
	return d.ipc.Ready()
}

func (d *Daemon) CDPProxyAddr() string {
	if d.proxy == nil {
		return ""
	}
	return d.proxy.Addr()
}

func (d *Daemon) Run(ctx context.Context) error {
	if d.browser != nil {
		if err := d.browser.Start(ctx); err != nil {
			return fmt.Errorf("start personal browser: %w", err)
		}
		defer d.browser.Close()

		stopProxy, err := d.startCDPProxy(ctx)
		if err != nil {
			return err
		}
		defer stopProxy()
	}
	defer d.closeActiveSession()
	return d.ipc.Serve(ctx, d.handleConnection)
}

func (d *Daemon) Close() error {
	d.closeActiveSession()
	if d.proxy != nil {
		_ = d.proxy.Close()
	}
	if d.browser != nil {
		_ = d.browser.Close()
	}
	return d.ipc.Close()
}

func (d *Daemon) startCDPProxy(ctx context.Context) (func(), error) {
	d.syncProxyUpstream()

	proxyCtx, cancel := context.WithCancel(ctx)
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- d.proxy.Serve(proxyCtx)
	}()

	select {
	case <-d.proxy.Ready():
	case err := <-serveDone:
		cancel()
		return nil, fmt.Errorf("start cdp proxy: %w", err)
	case <-ctx.Done():
		cancel()
		<-serveDone
		return nil, ctx.Err()
	}

	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		d.watchProxyUpstream(proxyCtx)
	}()

	return func() {
		cancel()
		_ = d.proxy.Close()
		<-watchDone
		<-serveDone
	}, nil
}

func (d *Daemon) syncProxyUpstream() {
	if d.proxy == nil || d.browser == nil {
		return
	}
	d.proxy.SetUpstream(cmp.Or(d.browser.BrowserWSURL(), d.browser.CDPAddr()))
}

func (d *Daemon) watchProxyUpstream(ctx context.Context) {
	for {
		changed := d.browser.Changed()
		select {
		case <-ctx.Done():
			return
		case <-changed:
			d.syncProxyUpstream()
		}
	}
}

func (d *Daemon) handleConnection(ctx context.Context, conn net.Conn) {
	handshakeCtx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	res, err := transport.ServerHandshake(handshakeCtx, conn, d.negotiateHello)
	cancel()
	if err != nil {
		return
	}

	sess := transport.NewStreamSession(conn)
	d.runViewingSession(ctx, res, sess)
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
		Codec:   string(media.NegotiateCodec(ch.Codecs, d.cfg.Codec)),
	}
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
		handler = d.serveBrowserSession
	}
	_ = handler(sessCtx, vs)
}

func (d *Daemon) lastFocusedPage() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastFocusedPageID
}

func (d *Daemon) setLastFocusedPage(pageID string) {
	if pageID == "" {
		return
	}
	d.mu.Lock()
	d.lastFocusedPageID = pageID
	d.mu.Unlock()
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

func RunDaemon(ctx context.Context, cfg DaemonConfig) error {
	daemon, err := NewDaemon(cfg)
	if err != nil {
		return err
	}
	defer daemon.Close()
	return daemon.Run(ctx)
}
