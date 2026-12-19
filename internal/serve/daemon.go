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
	if err := client.Connect(ctx); err != nil {
		return fmt.Errorf("%w: %v", errBrowserDisconnected, err)
	}
	defer client.Close()

	d.proxy.RegisterUserPage(client.FocusedPageID())

	if err := applyInitialViewport(ctx, client, vs.ClientHello.Viewport); err != nil {
		return fmt.Errorf("%w: %v", errBrowserDisconnected, err)
	}

	if err := sendInitialWorkspaceState(ctx, vs.Session, client.FocusedPageID()); err != nil {
		return err
	}

	codec := media.Codec(cmp.Or(vs.ServerHello.Codec, string(d.cfg.Codec)))
	enc, err := media.NewFFmpegEncoder(media.EncoderConfig{
		Codec:     codec,
		Width:     vs.ClientHello.Viewport.Width,
		Height:    vs.ClientHello.Viewport.Height,
		FFmpegBin: d.cfg.FFmpegBin,
	})
	if err != nil {
		return err
	}
	defer enc.Close()

	return streamSession(ctx, vs.Session, client, enc)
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

func streamSession(ctx context.Context, sess transport.Session, client *chrome.Client, enc media.Encoder) error {
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	frames, err := client.StartCapture(streamCtx)
	if err != nil {
		return fmt.Errorf("%w: %v", errBrowserDisconnected, err)
	}

	var browserDropped atomic.Bool
	var wg sync.WaitGroup
	wg.Go(func() {
		select {
		case <-client.Done():
			browserDropped.Store(true)
			cancel()
		case <-streamCtx.Done():
		}
	})

	videoErrCh := make(chan error, 1)
	wg.Go(func() {
		videoErrCh <- pumpCapturedFrames(streamCtx, sess, frames, enc)
	})

	ctrlErr := pumpControlMessages(streamCtx, sess, client, enc)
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

func pumpControlMessages(ctx context.Context, sess transport.Session, client *chrome.Client, enc media.Encoder) error {
	for {
		msg, err := sess.RecvControl(ctx)
		if err != nil {
			return err
		}
		if err := handleControlMessage(ctx, msg, client, enc); err != nil {
			if errors.Is(err, chrome.ErrClientClosed) {
				return fmt.Errorf("%w: %v", errBrowserDisconnected, err)
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
	}
}

func handleControlMessage(ctx context.Context, msg protocol.ControlMessage, client *chrome.Client, enc media.Encoder) error {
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
		if err := client.SetViewport(ctx, *msg.Resize); err != nil {
			return err
		}
		return enc.Reconfigure(msg.Resize.Width, msg.Resize.Height)
	default:
		return nil
	}
}

func sendInitialWorkspaceState(ctx context.Context, sess transport.Session, focusedPageID string) error {
	var pages []protocol.PageSummary
	if focusedPageID != "" {
		pages = []protocol.PageSummary{{
			PageID: focusedPageID,
			Space:  "user",
			Kind:   protocol.WorkspaceUser,
		}}
	}
	return sess.SendControl(ctx, protocol.ControlMessage{
		Type: protocol.MessageTypeWorkspaceState,
		WorkspaceState: &protocol.WorkspaceState{
			FocusedPageID: focusedPageID,
			Pages:         pages,
		},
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
