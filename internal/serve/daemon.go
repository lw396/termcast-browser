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
	"github.com/lw396/termcast-browser/internal/paths"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/transport"
)

const (
	DefaultCDPProxyAddr  = chrome.DefaultProxyListenAddr
	handshakeTimeout     = 10 * time.Second
	preemptNotifyTimeout = 200 * time.Millisecond
	preemptGraceTimeout  = 150 * time.Millisecond
)

type ViewingSession struct {
	ClientHello       protocol.ClientHello
	ServerHello       protocol.ServerHello
	Session           transport.Session
	KeyFrameRequests  <-chan struct{}
	TransportUpgrades <-chan struct{}
}

type ViewingSessionHandler func(ctx context.Context, vs *ViewingSession) error

type DaemonConfig struct {
	SocketPath     string
	CDPProxyAddr   string
	QUICAddr       string
	QUICTokenTTL   time.Duration
	ExternalCDPURL string
	UserDataDir    string
	ChromeBin      string
	FFmpegBin      string
	HWAccel        media.HWAccelMode
	InitialURL     string
	InitialWidth   int
	InitialHeight  int
	Codec          media.Codec
	OnSession      ViewingSessionHandler
}

type activeSession struct {
	switchable *transport.SwitchableSession
	keyFrameCh chan struct{}
	upgradeCh  chan struct{}
	cancel     context.CancelFunc
	ready      chan struct{}
	done       chan struct{}
}

func (a *activeSession) stop() {
	if a.cancel != nil {
		a.cancel()
	}
	if a.switchable != nil {
		_ = a.switchable.Close()
	}
	<-a.done
}

func (a *activeSession) preempt() {
	if a.switchable != nil {
		notifyCtx, cancel := context.WithTimeout(context.Background(), preemptNotifyTimeout)
		err := a.switchable.SendControl(notifyCtx, protocol.ControlMessage{
			Type: protocol.MessageTypeSessionPreempted,
		})
		cancel()
		if err == nil {
			timer := time.NewTimer(preemptGraceTimeout)
			select {
			case <-a.done:
				timer.Stop()
				return
			case <-a.switchable.Done():
				timer.Stop()
			case <-timer.C:
			}
		}
	}
	a.stop()
}

func (a *activeSession) triggerKeyFrame() {
	select {
	case a.keyFrameCh <- struct{}{}:
	default:
	}
}

func (a *activeSession) triggerTransportUpgrade() {
	select {
	case a.upgradeCh <- struct{}{}:
	default:
	}
}

type Daemon struct {
	cfg     DaemonConfig
	browser *chrome.Process
	proxy   *chrome.Proxy
	ipc     *IPCServer

	mu                sync.Mutex
	quicSrv           *quicServer
	active            *activeSession
	lastFocusedPageID string
}

func NewDaemon(cfg DaemonConfig) (*Daemon, error) {
	cfg.SocketPath = cmp.Or(cfg.SocketPath, paths.SocketPath())
	cfg.CDPProxyAddr = cmp.Or(cfg.CDPProxyAddr, DefaultCDPProxyAddr)
	cfg.UserDataDir = cmp.Or(cfg.UserDataDir, paths.ProfileDir())
	cfg.Codec = cmp.Or(cfg.Codec, media.DefaultCodec)
	if !media.IsSupportedCodec(cfg.Codec) {
		return nil, fmt.Errorf("serve: unsupported codec %q", cfg.Codec)
	}
	hwaccel, err := media.ParseHWAccelMode(string(cfg.HWAccel))
	if err != nil {
		return nil, fmt.Errorf("serve: %w", err)
	}
	cfg.HWAccel = hwaccel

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

func (d *Daemon) QUICAddr() string {
	d.mu.Lock()
	srv := d.quicSrv
	d.mu.Unlock()
	return srv.Addr()
}

func (d *Daemon) Run(ctx context.Context) error {
	quicSrv, err := startQUICServer(d.cfg.QUICAddr, d.cfg.QUICTokenTTL)
	if err != nil {
		return err
	}
	d.setQUICServer(quicSrv)
	defer d.closeQUICServer()

	if d.browser != nil {
		if err := d.browser.Start(ctx); err != nil {
			return fmt.Errorf("start personal browser: %w", err)
		}
		defer func() { _ = d.browser.Close() }()

		stopProxy, err := d.startCDPProxy(ctx)
		if err != nil {
			return err
		}
		defer stopProxy()
	}

	if quicSrv != nil {
		quicCtx, cancelQUIC := context.WithCancel(ctx)
		quicDone := make(chan struct{})
		go func() {
			defer close(quicDone)
			quicSrv.Serve(quicCtx, quicUpgradeCallbacks{
				prepare: d.waitActiveReady,
				begin:   d.beginUpgradeActiveSession,
				commit:  d.commitUpgradeActiveSession,
			})
		}()
		defer func() {
			cancelQUIC()
			d.closeQUICServer()
			<-quicDone
		}()
	}

	defer d.closeActiveSession()
	return d.ipc.Serve(ctx, d.handleConnection)
}

func (d *Daemon) Close() error {
	d.closeActiveSession()
	d.closeQUICServer()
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
		err := <-serveDone
		_ = err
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
		err := <-serveDone
		_ = err
	}, nil
}

func (d *Daemon) syncProxyUpstream() {
	if d.proxy == nil || d.browser == nil {
		return
	}
	d.proxy.SetUpstream(d.browser.Endpoint())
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
	current := &activeSession{
		keyFrameCh: make(chan struct{}, 1),
		upgradeCh:  make(chan struct{}, 1),
		ready:      make(chan struct{}),
		done:       make(chan struct{}),
	}

	handshakeCtx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	res, err := transport.ServerHandshake(handshakeCtx, conn, func(ch protocol.ClientHello) protocol.ServerHello {
		return d.negotiateHello(ch, current)
	})
	cancel()
	if err != nil {
		d.revokeQUICTokens(current)
		close(current.done)
		return
	}

	current.switchable = transport.NewSwitchableSession(transport.NewStreamSession(conn))
	d.runViewingSession(ctx, res, current)
}

func (d *Daemon) negotiateHello(ch protocol.ClientHello, target *activeSession) protocol.ServerHello {
	if ch.Version != protocol.Version {
		return protocol.ServerHello{
			Version: protocol.Version,
			Error:   fmt.Sprintf("unsupported protocol version %d (server supports %d)", ch.Version, protocol.Version),
		}
	}

	negotiated := media.NegotiateCodec(ch.Codecs, d.cfg.Codec)
	idleLossless := ch.IdleLossless && negotiated.IsInterFrame()
	hello := protocol.ServerHello{
		Version:         protocol.Version,
		Codec:           string(negotiated),
		IdleLossless:    idleLossless,
		TileDiff:        ch.TileDiff && idleLossless,
		NetworkFeedback: ch.NetworkFeedback && negotiated.IsInterFrame(),
	}
	if ch.QUIC {
		hello.QUIC = d.issueQUICBootstrap(target, ch.SSHConnection)
	}
	return hello
}

func (d *Daemon) runViewingSession(ctx context.Context, res transport.HandshakeResult, current *activeSession) {
	sessCtx, cancel := context.WithCancel(ctx)
	current.cancel = cancel

	prev := d.swapActive(current)
	defer func() {
		cancel()
		d.revokeQUICTokens(current)
		_ = current.switchable.Close()
		d.clearActive(current)
		close(current.done)
	}()

	if prev != nil {
		d.revokeQUICTokens(prev)
		prev.preempt()
	}
	close(current.ready)
	if sessCtx.Err() != nil {
		return
	}

	vs := &ViewingSession{
		ClientHello:       res.Client,
		ServerHello:       res.Server,
		Session:           current.switchable,
		KeyFrameRequests:  current.keyFrameCh,
		TransportUpgrades: current.upgradeCh,
	}
	handler := d.cfg.OnSession
	if handler == nil {
		handler = d.serveBrowserSession
	}
	_ = handler(sessCtx, vs)
}

func (d *Daemon) setQUICServer(srv *quicServer) {
	d.mu.Lock()
	d.quicSrv = srv
	d.mu.Unlock()
}

func (d *Daemon) closeQUICServer() {
	d.mu.Lock()
	srv := d.quicSrv
	d.quicSrv = nil
	d.mu.Unlock()
	if srv != nil {
		_ = srv.Close()
	}
}

func (d *Daemon) issueQUICBootstrap(target *activeSession, sshConnection string) *protocol.QUICBootstrap {
	d.mu.Lock()
	srv := d.quicSrv
	d.mu.Unlock()
	return srv.IssueBootstrap(target, sshConnection)
}

func (d *Daemon) revokeQUICTokens(target *activeSession) {
	d.mu.Lock()
	srv := d.quicSrv
	d.mu.Unlock()
	srv.RevokeSession(target)
}

func (d *Daemon) waitActiveReady(ctx context.Context, target *activeSession) error {
	select {
	case <-target.ready:
	case <-target.done:
		return errors.New("viewing session closed")
	case <-ctx.Done():
		return ctx.Err()
	}

	d.mu.Lock()
	isCurrent := d.active == target
	d.mu.Unlock()
	if !isCurrent {
		return errors.New("viewing session is no longer active")
	}
	return nil
}

func (d *Daemon) beginUpgradeActiveSession(target *activeSession) (*transport.PendingUpgrade, error) {
	d.mu.Lock()
	isCurrent := d.active == target
	d.mu.Unlock()
	if !isCurrent {
		return nil, errors.New("viewing session is no longer active")
	}
	return target.switchable.BeginUpgrade()
}

func (d *Daemon) commitUpgradeActiveSession(
	target *activeSession,
	pending *transport.PendingUpgrade,
	next *transport.QUICSession,
) error {
	d.mu.Lock()
	isCurrent := d.active == target
	d.mu.Unlock()
	if !isCurrent {
		pending.Abort()
		return errors.New("viewing session is no longer active")
	}
	if err := pending.Commit(next); err != nil {
		return err
	}
	target.triggerTransportUpgrade()
	target.triggerKeyFrame()
	return nil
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
	defer func() { _ = daemon.Close() }()
	return daemon.Run(ctx)
}
