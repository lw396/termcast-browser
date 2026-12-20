package serve

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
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

func (d *Daemon) serveBrowserSession(ctx context.Context, vs *ViewingSession) error {
	for {
		restarted := d.browser.Changed()
		d.syncProxyUpstream()
		cdpEndpoint := cmp.Or(d.browser.BrowserWSURL(), d.browser.CDPAddr())
		err := d.attachAndStream(ctx, vs, cdpEndpoint)
		if err == nil || ctx.Err() != nil {
			return nil
		}
		if !errors.Is(err, errBrowserDisconnected) {
			return err
		}
		if !waitForBrowserRecovery(ctx, restarted) {
			return ctx.Err()
		}
	}
}

func (d *Daemon) attachAndStream(ctx context.Context, vs *ViewingSession, cdpAddr string) error {
	client := chrome.NewClientWithConfig(chrome.ClientConfig{
		CDPAddr:        cdpAddr,
		Proxy:          d.proxy,
		PreferredFocus: d.lastFocusedPage(),
	})
	if err := client.Connect(ctx); err != nil {
		return fmt.Errorf("%w: %v", errBrowserDisconnected, err)
	}
	defer client.Close()

	if err := applyInitialViewport(ctx, client, vs.ClientHello.Viewport); err != nil {
		return fmt.Errorf("%w: %v", errBrowserDisconnected, err)
	}
	state := client.WorkspaceState()
	d.setLastFocusedPage(state.FocusedPageID)
	if err := sendWorkspaceState(ctx, vs.Session, state); err != nil {
		return err
	}

	enc, err := d.newSessionEncoder(vs, client)
	if err != nil {
		return err
	}
	defer enc.Close()

	var captureFormat string
	if d.negotiatedCodec(vs) == media.CodecRaw {
		captureFormat = "png"
	}
	return d.streamSession(ctx, sessionStream{
		sess:          vs.Session,
		client:        client,
		enc:           enc,
		captureFormat: captureFormat,
	})
}

func (d *Daemon) negotiatedCodec(vs *ViewingSession) media.Codec {
	return media.Codec(cmp.Or(vs.ServerHello.Codec, string(d.cfg.Codec)))
}

func (d *Daemon) newSessionEncoder(vs *ViewingSession, client *chrome.Client) (media.Encoder, error) {
	width := vs.ClientHello.Viewport.Width
	height := vs.ClientHello.Viewport.Height
	if focused, ok := client.FocusedPage(); ok && focused.Width > 0 && focused.Height > 0 {
		width, height = focused.Width, focused.Height
	}
	return media.NewEncoder(media.EncoderConfig{
		Codec:     d.negotiatedCodec(vs),
		Width:     width,
		Height:    height,
		FFmpegBin: d.cfg.FFmpegBin,
	})
}

func applyInitialViewport(ctx context.Context, client *chrome.Client, vp protocol.Viewport) error {
	if vp.Width <= 0 || vp.Height <= 0 {
		return nil
	}
	return client.SetViewport(ctx, vp)
}

type sessionStream struct {
	sess          transport.Session
	client        *chrome.Client
	enc           media.Encoder
	captureFormat string
}

func (d *Daemon) streamSession(ctx context.Context, stream sessionStream) error {
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	frames, err := stream.client.StartCaptureWithOptions(streamCtx, chrome.CaptureOptions{
		Format: stream.captureFormat,
	})
	if err != nil {
		return fmt.Errorf("%w: %v", errBrowserDisconnected, err)
	}

	stateCh, unsubState := stream.client.WatchState()
	defer unsubState()

	var browserDropped atomic.Bool
	var wg sync.WaitGroup
	wg.Go(func() { watchBrowserDrop(streamCtx, stream.client.Done(), &browserDropped, cancel) })
	wg.Go(func() { d.pumpWorkspaceStates(streamCtx, stream.sess, stateCh) })

	videoErrCh := make(chan error, 1)
	wg.Go(func() {
		err := pumpCapturedFrames(streamCtx, stream.sess, frames, stream.enc)
		videoErrCh <- err
		if err != nil {
			cancel()
		}
	})

	ctrlErr := d.pumpControlMessages(streamCtx, stream.sess, stream.client)
	cancel()
	wg.Wait()

	if browserDropped.Load() && ctx.Err() == nil {
		return errBrowserDisconnected
	}
	if videoErr := <-videoErrCh; videoErr != nil && ctx.Err() == nil {
		return videoErr
	}
	return ctrlErr
}

func watchBrowserDrop(ctx context.Context, done <-chan struct{}, dropped *atomic.Bool, cancel context.CancelFunc) {
	select {
	case <-done:
		dropped.Store(true)
		cancel()
	case <-ctx.Done():
	}
}

func pumpCapturedFrames(ctx context.Context, sess transport.Session, frames <-chan chrome.CapturedFrame, enc media.Encoder) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case captured, ok := <-frames:
			if !ok {
				return nil
			}
			pkt, err := enc.Encode(&media.Frame{
				Width:     captured.Width,
				Height:    captured.Height,
				Stride:    captured.Width * 4,
				Format:    media.PixelFormatRGBA,
				Data:      captured.Data,
				Timestamp: captured.Timestamp,
			})
			if err != nil {
				return err
			}
			if err := sess.SendVideo(ctx, transport.VideoPacket{
				Codec:     string(pkt.Codec),
				Data:      pkt.Data,
				Timestamp: pkt.Timestamp,
				KeyFrame:  pkt.KeyFrame,
			}); err != nil {
				return err
			}
		}
	}
}

func (d *Daemon) pumpControlMessages(ctx context.Context, sess transport.Session, client *chrome.Client) error {
	for {
		msg, err := sess.RecvControl(ctx)
		if err != nil {
			return err
		}
		if err := d.handleControlMessage(ctx, msg, client); err != nil {
			if errors.Is(err, chrome.ErrClientClosed) {
				return fmt.Errorf("%w: %v", errBrowserDisconnected, err)
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
	}
}

func (d *Daemon) handleControlMessage(ctx context.Context, msg protocol.ControlMessage, client *chrome.Client) error {
	switch msg.Type {
	case protocol.MessageTypeMouse:
		if msg.Mouse == nil {
			return nil
		}
		return client.DispatchMouse(ctx, *msg.Mouse)
	case protocol.MessageTypeKey:
		if msg.Key == nil {
			return nil
		}
		return client.DispatchKey(ctx, *msg.Key)
	case protocol.MessageTypeResize:
		if msg.Resize == nil || msg.Resize.Width <= 0 || msg.Resize.Height <= 0 {
			return nil
		}
		return client.SetViewport(ctx, *msg.Resize)
	case protocol.MessageTypeNavigate:
		if msg.Navigate == nil {
			return nil
		}
		return handleNavigateControl(ctx, client, *msg.Navigate)
	case protocol.MessageTypeTab:
		if msg.Tab == nil {
			return nil
		}
		return handleTabControl(ctx, client, *msg.Tab)
	case protocol.MessageTypeTakeover:
		if msg.Takeover == nil || d.proxy == nil {
			return nil
		}
		return d.proxy.SetAgentPaused(msg.Takeover.Space, msg.Takeover.Paused)
	default:
		return nil
	}
}

func handleNavigateControl(ctx context.Context, client *chrome.Client, evt protocol.NavigateEvent) error {
	switch evt.Action {
	case protocol.NavigateURL:
		return client.Navigate(ctx, evt.URL)
	case protocol.NavigateBack:
		return client.Back(ctx)
	case protocol.NavigateForward:
		return client.Forward(ctx)
	case protocol.NavigateReload:
		return client.Reload(ctx)
	default:
		return nil
	}
}

func handleTabControl(ctx context.Context, client *chrome.Client, evt protocol.TabEvent) error {
	switch evt.Action {
	case protocol.TabNew:
		_, err := client.NewTab(ctx, evt.URL)
		return err
	case protocol.TabClose:
		return client.CloseTab(ctx, evt.PageID)
	case protocol.TabSelect:
		return client.SelectPage(ctx, evt.PageID)
	default:
		return nil
	}
}

func (d *Daemon) pumpWorkspaceStates(ctx context.Context, sess transport.Session, states <-chan protocol.WorkspaceState) {
	for {
		select {
		case <-ctx.Done():
			return
		case state, ok := <-states:
			if !ok {
				return
			}
			d.setLastFocusedPage(state.FocusedPageID)
			if err := sendWorkspaceState(ctx, sess, state); err != nil {
				return
			}
		}
	}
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

func sendWorkspaceState(ctx context.Context, sess transport.Session, state protocol.WorkspaceState) error {
	return sess.SendControl(ctx, protocol.ControlMessage{
		Type:           protocol.MessageTypeWorkspaceState,
		WorkspaceState: &state,
	})
}

func waitForBrowserRecovery(ctx context.Context, restarted <-chan struct{}) bool {
	timer := time.NewTimer(browserRetryDelay)
	defer timer.Stop()
	select {
	case <-restarted:
		return true
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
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
