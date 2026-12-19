package serve

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"sync/atomic"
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

	if cfg.OnSession == nil {
		d.browser = chrome.NewProcess(chrome.ProcessConfig{
			Binary:         cfg.ChromeBin,
			ExternalCDPURL: cfg.ExternalCDPURL,
			UserDataDir:    cfg.UserDataDir,
			InitialURL:     cfg.InitialURL,
			InitialWidth:   cfg.InitialWidth,
			InitialHeight:  cfg.InitialHeight,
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

func (d *Daemon) CDPProxyAddr() string {
	return d.proxy.Addr()
}

func (d *Daemon) Proxy() *chrome.Proxy {
	return d.proxy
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
		handler = d.serveBrowserSession
	}
	_ = handler(sessCtx, vs)
}

func (d *Daemon) serveBrowserSession(ctx context.Context, vs *ViewingSession) error {
	if d.browser == nil {
		return defaultViewingSessionLoop(ctx, vs)
	}

	for {
		restarted := d.browser.Changed()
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
	client := chrome.NewClient(cdpAddr)
	prevFocused := d.configureInitialClient(client)
	if err := client.Connect(ctx); err != nil {
		return fmt.Errorf("%w: %v", errBrowserDisconnected, err)
	}
	defer client.Close()

	d.restoreProxyAndFocus(ctx, client, prevFocused)
	if err := applyInitialViewport(ctx, client, vs.ClientHello.Viewport); err != nil {
		return fmt.Errorf("%w: %v", errBrowserDisconnected, err)
	}
	if err := sendWorkspaceState(ctx, vs.Session, client.WorkspaceState()); err != nil {
		return err
	}

	enc, err := d.newSessionEncoder(vs, client)
	if err != nil {
		return err
	}
	defer enc.Close()

	return d.streamSession(ctx, vs.Session, sessionControl{client: client, enc: enc})
}

func (d *Daemon) configureInitialClient(client *chrome.Client) string {
	if d.proxy == nil {
		return ""
	}
	client.SetExcludeInitialTarget(d.proxy.IsAgentPage)
	prevFocused := d.proxy.WorkspaceState().FocusedPageID
	if prevFocused != "" {
		client.SetPreferredInitialFocus(prevFocused)
	}
	return prevFocused
}

func (d *Daemon) restoreProxyAndFocus(ctx context.Context, client *chrome.Client, prevFocused string) {
	if d.proxy == nil {
		return
	}
	d.registerUserPages(client.WorkspaceState())
	client.SyncAgentPages(d.proxy.AgentPages())
	if prevFocused != "" && client.FocusedPageID() != prevFocused {
		_ = client.SelectPage(ctx, prevFocused)
	}
	d.proxy.SetFocusedPage(client.FocusedPageID())
}

func (d *Daemon) newSessionEncoder(vs *ViewingSession, client *chrome.Client) (media.Encoder, error) {
	width := vs.ClientHello.Viewport.Width
	height := vs.ClientHello.Viewport.Height
	if focused, ok := client.FocusedPage(); ok && focused.Kind == protocol.WorkspaceAgent && focused.Width > 0 && focused.Height > 0 {
		width, height = focused.Width, focused.Height
	}
	codec := media.Codec(cmp.Or(vs.ServerHello.Codec, string(d.cfg.Codec)))
	return media.NewFFmpegEncoder(media.EncoderConfig{
		Codec:     codec,
		Width:     width,
		Height:    height,
		FFmpegBin: d.cfg.FFmpegBin,
	})
}

func applyInitialViewport(ctx context.Context, client *chrome.Client, vp protocol.Viewport) error {
	if vp.Width <= 0 || vp.Height <= 0 {
		return nil
	}
	return client.SetViewport(ctx, protocol.ResizeEvent{
		Width:             vp.Width,
		Height:            vp.Height,
		DeviceScaleFactor: vp.DeviceScaleFactor,
	})
}

type sessionControl struct {
	client *chrome.Client
	enc    media.Encoder
}

func (d *Daemon) streamSession(ctx context.Context, sess transport.Session, ctrl sessionControl) error {
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	frames, err := ctrl.client.StartCapture(streamCtx)
	if err != nil {
		return fmt.Errorf("%w: %v", errBrowserDisconnected, err)
	}

	stateCh, unsubState := ctrl.client.WatchState()
	defer unsubState()

	proxyStateCh, unsubProxy := d.watchProxyStates(ctrl.client)
	defer unsubProxy()

	var browserDropped atomic.Bool
	var wg sync.WaitGroup
	wg.Go(func() { watchBrowserDrop(streamCtx, ctrl.client.Done(), &browserDropped, cancel) })
	wg.Go(func() { d.pumpWorkspaceStates(streamCtx, sess, stateCh) })
	if proxyStateCh != nil {
		wg.Go(func() { d.pumpProxyStates(streamCtx, ctrl.client, proxyStateCh) })
	}

	videoErrCh := make(chan error, 1)
	wg.Go(func() { videoErrCh <- pumpCapturedFrames(streamCtx, sess, frames, ctrl.enc) })

	ctrlErr := d.pumpControlMessages(streamCtx, sess, ctrl)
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

func (d *Daemon) watchProxyStates(client *chrome.Client) (<-chan protocol.WorkspaceState, func()) {
	if d.proxy == nil {
		return nil, func() {}
	}
	ch, unsub := d.proxy.WatchState()
	client.SyncAgentPages(d.proxy.AgentPages())
	return ch, unsub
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

func (d *Daemon) pumpControlMessages(ctx context.Context, sess transport.Session, ctrl sessionControl) error {
	for {
		msg, err := sess.RecvControl(ctx)
		if err != nil {
			return err
		}
		if err := d.handleControlMessage(ctx, msg, ctrl); err != nil {
			if errors.Is(err, chrome.ErrClientClosed) {
				return fmt.Errorf("%w: %v", errBrowserDisconnected, err)
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
	}
}

func (d *Daemon) handleControlMessage(ctx context.Context, msg protocol.ControlMessage, ctrl sessionControl) error {
	switch msg.Type {
	case protocol.MessageTypeMouse:
		if msg.Mouse == nil {
			return nil
		}
		return ctrl.client.DispatchMouse(ctx, *msg.Mouse)
	case protocol.MessageTypeKey:
		if msg.Key == nil {
			return nil
		}
		return ctrl.client.DispatchKey(ctx, *msg.Key)
	case protocol.MessageTypeResize:
		if msg.Resize == nil || msg.Resize.Width <= 0 || msg.Resize.Height <= 0 {
			return nil
		}
		return d.handleResizeControl(ctx, ctrl, *msg.Resize)
	case protocol.MessageTypeNavigate:
		if msg.Navigate == nil {
			return nil
		}
		return handleNavigateControl(ctx, ctrl.client, *msg.Navigate)
	case protocol.MessageTypeTab:
		if msg.Tab == nil {
			return nil
		}
		return d.handleTabControl(ctx, ctrl, *msg.Tab)
	case protocol.MessageTypeTakeover:
		if msg.Takeover == nil || d.proxy == nil {
			return nil
		}
		return d.proxy.SetAgentPaused(msg.Takeover.Space, msg.Takeover.Paused)
	default:
		return nil
	}
}

func (d *Daemon) handleResizeControl(ctx context.Context, ctrl sessionControl, evt protocol.ResizeEvent) error {
	if err := ctrl.client.SetViewport(ctx, evt); err != nil {
		return err
	}
	if focused, ok := ctrl.client.FocusedPage(); ok && focused.Kind == protocol.WorkspaceAgent {
		return nil
	}
	return ctrl.enc.Reconfigure(evt.Width, evt.Height)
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

func (d *Daemon) handleTabControl(ctx context.Context, ctrl sessionControl, evt protocol.TabEvent) error {
	switch evt.Action {
	case protocol.TabNew:
		pageID, err := ctrl.client.NewTab(ctx, evt.URL)
		if err != nil {
			return err
		}
		if d.proxy != nil {
			d.proxy.RegisterUserPage(pageID)
		}
		return reconfigureForFocusedPage(ctrl)
	case protocol.TabClose:
		targetID := cmp.Or(evt.PageID, ctrl.client.FocusedPageID())
		if err := ctrl.client.CloseTab(ctx, targetID); err != nil {
			return err
		}
		if d.proxy != nil {
			d.proxy.UnregisterPage(targetID)
		}
		return reconfigureForFocusedPage(ctrl)
	case protocol.TabSelect:
		if err := ctrl.client.SelectPage(ctx, evt.PageID); err != nil {
			return err
		}
		return reconfigureForFocusedPage(ctrl)
	default:
		return nil
	}
}

func reconfigureForFocusedPage(ctrl sessionControl) error {
	focused, ok := ctrl.client.FocusedPage()
	if !ok || focused.Width <= 0 || focused.Height <= 0 {
		return nil
	}
	return ctrl.enc.Reconfigure(focused.Width, focused.Height)
}

func (d *Daemon) pumpProxyStates(ctx context.Context, client *chrome.Client, states <-chan protocol.WorkspaceState) {
	for {
		select {
		case <-ctx.Done():
			return
		case state, ok := <-states:
			if !ok {
				return
			}
			client.SyncAgentPages(agentPagesFromState(state))
		}
	}
}

func agentPagesFromState(state protocol.WorkspaceState) []protocol.PageSummary {
	var out []protocol.PageSummary
	for _, p := range state.Pages {
		if p.Kind == protocol.WorkspaceAgent {
			out = append(out, p)
		}
	}
	return out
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
			d.registerUserPages(state)
			if d.proxy != nil {
				d.proxy.SetFocusedPage(state.FocusedPageID)
			}
			if err := sendWorkspaceState(ctx, sess, state); err != nil {
				return
			}
		}
	}
}

func (d *Daemon) registerUserPages(state protocol.WorkspaceState) {
	if d.proxy == nil {
		return
	}
	for _, p := range state.Pages {
		if p.Kind == protocol.WorkspaceUser && p.PageID != "" {
			d.proxy.RegisterUserPage(p.PageID)
		}
	}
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
