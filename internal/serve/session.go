package serve

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/transport"
)

const (
	browserRetryDelay = 150 * time.Millisecond
	cdpInputTimeout   = 500 * time.Millisecond
	cdpControlTimeout = 2 * time.Second
)

var errBrowserDisconnected = errors.New("serve: browser disconnected")

type sessionStream struct {
	sess              transport.Session
	client            *chrome.Client
	enc               media.Encoder
	bitrateCtrl       *media.BitrateController
	adaptive          *sessionAdaptive
	slowLoop          *slowLoopController
	metrics           *pipelineMetrics
	status            *sessionStatusTracker
	captureFormat     chrome.ScreencastFormat
	idleLossless      bool
	tileDiff          bool
	keyFrameRequests  <-chan struct{}
	transportUpgrades <-chan struct{}
}

type sessionAttachSpec struct {
	vs      *ViewingSession
	cdpAddr string
	state   *sessionState
}

func (d *Daemon) serveBrowserSession(ctx context.Context, vs *ViewingSession) error {
	state := newSessionState(vs.ClientHello)
	for {
		restarted := d.browser.Changed()
		d.syncProxyUpstream()
		err := d.attachAndStream(ctx, sessionAttachSpec{vs: vs, cdpAddr: d.browser.Endpoint(), state: state})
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

func (d *Daemon) attachAndStream(ctx context.Context, spec sessionAttachSpec) error {
	client := chrome.NewClientWithConfig(chrome.ClientConfig{
		CDPAddr:        spec.cdpAddr,
		Proxy:          d.proxy,
		PreferredFocus: d.lastFocusedPage(),
	})
	if err := client.Connect(ctx); err != nil {
		return fmt.Errorf("%w: %w", errBrowserDisconnected, err)
	}
	defer func() { _ = client.Close() }()

	if err := applyInitialViewport(ctx, client, spec.vs.ClientHello.Viewport); err != nil {
		return fmt.Errorf("%w: %w", errBrowserDisconnected, err)
	}
	wsState := client.WorkspaceState()
	d.setLastFocusedPage(wsState.FocusedPageID)
	if err := sendWorkspaceState(ctx, spec.vs.Session, wsState); err != nil {
		return err
	}

	stream, err := d.prepareSessionStream(ctx, spec.vs, client, spec.state)
	if err != nil {
		return err
	}
	defer func() { _ = stream.enc.Close() }()
	return d.streamSession(ctx, stream)
}

func (d *Daemon) prepareSessionStream(ctx context.Context, vs *ViewingSession, client *chrome.Client, state *sessionState) (sessionStream, error) {
	if state == nil {
		state = newSessionState(vs.ClientHello)
	}
	width, height := resolveInitialVideoSize(vs, client)
	codec := d.negotiatedCodec(vs)
	activeQuality := state.currentQuality()

	enc, err := d.newSessionEncoder(sessionEncoderSpec{codec: codec, width: width, height: height, quality: activeQuality})
	if err != nil {
		return sessionStream{}, err
	}

	stream := d.buildSessionStream(sessionBuildSpec{
		vs: vs, client: client, enc: enc, codec: codec,
		quality: activeQuality, width: width, height: height, state: state,
	})
	if err := stream.status.emitInitial(ctx); err != nil {
		_ = enc.Close()
		return sessionStream{}, err
	}
	return stream, nil
}

type sessionBuildSpec struct {
	vs      *ViewingSession
	client  *chrome.Client
	enc     media.Encoder
	codec   media.Codec
	quality media.QualityPreset
	width   int
	height  int
	state   *sessionState
}

func (d *Daemon) buildSessionStream(spec sessionBuildSpec) sessionStream {
	bitrateCtrl := newSessionBitrateController(spec.enc, bitrateInit{width: spec.width, height: spec.height, quality: spec.quality})
	adaptive := newSessionAdaptive(adaptiveSpec{codec: spec.codec, width: spec.width, height: spec.height})
	attachFastLoop(adaptive, spec.client)
	metrics := newPipelineMetrics()
	slowLoop := newSlowLoopController(slowLoopSpec{
		enc: spec.enc, bitrateCtrl: bitrateCtrl, adaptive: adaptive,
		metrics: metrics, quality: spec.quality, width: spec.width, height: spec.height,
	})
	status := newSessionStatusTracker(sessionStatusSpec{
		sess: spec.vs.Session, codec: spec.codec, enc: spec.enc,
		bitrateCtrl: bitrateCtrl, adaptive: adaptive, slowLoop: slowLoop,
		quality: spec.quality, onQualityChanged: spec.state.setQuality,
		cdpProxyAddr: d.CDPProxyAddr(), profileDir: d.cfg.UserDataDir, metrics: metrics,
	})
	return sessionStream{
		sess: spec.vs.Session, client: spec.client, enc: spec.enc,
		bitrateCtrl: bitrateCtrl, adaptive: adaptive, slowLoop: slowLoop,
		metrics: metrics, status: status, captureFormat: captureFormatForCodec(spec.codec),
		idleLossless: spec.vs.ServerHello.IdleLossless, tileDiff: spec.vs.ServerHello.TileDiff,
		keyFrameRequests: spec.vs.KeyFrameRequests, transportUpgrades: spec.vs.TransportUpgrades,
	}
}

func captureFormatForCodec(codec media.Codec) chrome.ScreencastFormat {
	if codec == media.CodecRaw {
		return chrome.ScreencastFormatPNG
	}
	return ""
}

func (d *Daemon) negotiatedCodec(vs *ViewingSession) media.Codec {
	return media.Codec(cmp.Or(vs.ServerHello.Codec, string(d.cfg.Codec)))
}

func applyInitialViewport(ctx context.Context, client *chrome.Client, vp protocol.Viewport) error {
	if vp.Width <= 0 || vp.Height <= 0 {
		return nil
	}
	return client.SetViewport(ctx, vp)
}

type sessionSources struct {
	frames      <-chan chrome.CapturedFrame
	clipboardCh <-chan string
	stateCh     <-chan protocol.WorkspaceState
	unsubState  func()
}

func startSessionSources(ctx context.Context, stream sessionStream, opts sessionSourceOpts) (sessionSources, error) {
	frames, err := stream.client.StartCaptureWithOptions(ctx, opts.capture.captureOptions(stream, opts.anchorReqs))
	if err != nil {
		return sessionSources{}, fmt.Errorf("%w: %w", errBrowserDisconnected, err)
	}
	clipboardCh, err := stream.client.StartClipboard(ctx)
	if err != nil {
		return sessionSources{}, fmt.Errorf("%w: %w", errBrowserDisconnected, err)
	}
	stateCh, unsubState := stream.client.WatchState()
	return sessionSources{frames: frames, clipboardCh: clipboardCh, stateCh: stateCh, unsubState: unsubState}, nil
}

type streamExitInput struct {
	clientDone     <-chan struct{}
	browserDropped bool
	ctrlErr        error
	videoErr       error
}

func classifyStreamExit(ctx context.Context, in streamExitInput) error {
	if in.browserDropped && ctx.Err() == nil {
		return errBrowserDisconnected
	}
	select {
	case <-in.clientDone:
		if ctx.Err() == nil {
			return errBrowserDisconnected
		}
	default:
	}
	if errors.Is(in.ctrlErr, errBrowserDisconnected) && ctx.Err() == nil {
		return in.ctrlErr
	}
	if in.videoErr != nil && ctx.Err() == nil {
		return in.videoErr
	}
	return in.ctrlErr
}

type sessionPumpWiring struct {
	frames        <-chan chrome.CapturedFrame
	pliCh         <-chan struct{}
	forceKeyCh    <-chan struct{}
	anchorReqCh   chan<- struct{}
	captureWiring captureSourceWiring
}

func buildFramePump(stream sessionStream, wired sessionPumpWiring) framePump {
	var onStatusCheck func(context.Context) error
	if stream.status != nil {
		onStatusCheck = stream.status.emitIfChanged
	}
	return framePump{
		sess: stream.sess, frames: wired.frames, enc: stream.enc,
		keyFrameRequests: stream.keyFrameRequests, transportUpgrades: stream.transportUpgrades,
		forceKeyRequests: wired.forceKeyCh, pliRequests: wired.pliCh, anchorRequests: wired.anchorReqCh,
		captureSource: wired.captureWiring.ctrl, captureResets: wired.captureWiring.resetCh,
		bitrateCtrl: stream.bitrateCtrl, adaptive: stream.adaptive, slowLoop: stream.slowLoop,
		metrics: stream.metrics, statusInterval: defaultMetricsEmitInterval,
		tileDiff: stream.tileDiff, onStatusCheck: onStatusCheck,
	}
}

func (d *Daemon) streamSession(ctx context.Context, stream sessionStream) error {
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var anchorReqCh chan struct{}
	if stream.tileDiff && stream.idleLossless {
		anchorReqCh = make(chan struct{}, 1)
	}
	captureWiring := newCaptureSourceWiring(stream)
	src, err := startSessionSources(streamCtx, stream, sessionSourceOpts{anchorReqs: anchorReqCh, capture: captureWiring})
	if err != nil {
		return err
	}
	defer src.unsubState()

	pliCh, forceKeyCh := make(chan struct{}, 1), make(chan struct{}, 1)
	videoErrCh := make(chan error, 1)
	var browserDropped atomic.Bool
	var wg sync.WaitGroup
	wg.Go(func() { watchBrowserDrop(streamCtx, stream.client.Done(), &browserDropped, cancel) })
	wg.Go(func() { d.pumpWorkspaceStates(streamCtx, stream.sess, src.stateCh) })
	wg.Go(func() { pumpClipboardEvents(streamCtx, stream.sess, src.clipboardCh) })
	pump := buildFramePump(stream, sessionPumpWiring{
		frames: src.frames, pliCh: pliCh, forceKeyCh: forceKeyCh,
		anchorReqCh: anchorReqCh, captureWiring: captureWiring,
	})
	wg.Go(func() { defer cancel(); videoErrCh <- pumpCapturedFrames(streamCtx, pump) })

	ctrlErr := d.pumpControlMessages(streamCtx, stream.sess, controlHandler{
		client: stream.client, pliCh: pliCh, forceKeyCh: forceKeyCh,
		status: stream.status, adaptive: stream.adaptive,
	})
	cancel()
	wg.Wait()

	return classifyStreamExit(ctx, streamExitInput{
		clientDone: stream.client.Done(), browserDropped: browserDropped.Load(),
		ctrlErr: ctrlErr, videoErr: <-videoErrCh,
	})
}

func watchBrowserDrop(ctx context.Context, done <-chan struct{}, dropped *atomic.Bool, cancel context.CancelFunc) {
	select {
	case <-done:
		dropped.Store(true)
		cancel()
	case <-ctx.Done():
	}
}

type controlHandler struct {
	client     *chrome.Client
	pliCh      chan<- struct{}
	forceKeyCh chan<- struct{}
	status     *sessionStatusTracker
	adaptive   *sessionAdaptive
}

func signalNonBlocking(ch chan<- struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (d *Daemon) pumpControlMessages(ctx context.Context, sess transport.Session, handler controlHandler) error {
	for {
		msg, err := sess.RecvControl(ctx)
		if err != nil {
			return err
		}
		if err := handler.handle(ctx, msg); err != nil {
			if errors.Is(err, chrome.ErrClientClosed) {
				return fmt.Errorf("%w: %w", errBrowserDisconnected, err)
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
	}
}

func callWithTimeout(ctx context.Context, timeout time.Duration, fn func(context.Context) error) error {
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return fn(callCtx)
}

func (h controlHandler) handle(ctx context.Context, msg protocol.ControlMessage) error {
	switch msg.Type {
	case protocol.MessageTypeMouse, protocol.MessageTypeKey, protocol.MessageTypePaste:
		return h.handleInputControl(ctx, msg)
	case protocol.MessageTypeResize, protocol.MessageTypeNavigate, protocol.MessageTypeTab, protocol.MessageTypeZoom:
		return h.handlePageControl(ctx, msg)
	case protocol.MessageTypeTakeover:
		if msg.Takeover == nil {
			return nil
		}
		return h.client.SetAgentPaused(msg.Takeover.Space, msg.Takeover.Paused)
	case protocol.MessageTypeRequestKeyFrame:
		signalNonBlocking(h.pliCh)
		return nil
	case protocol.MessageTypeStreamSettings:
		if msg.StreamSettings == nil || h.status == nil {
			return nil
		}
		changed, err := h.status.applyStreamSettings(ctx, *msg.StreamSettings)
		if err == nil && changed {
			signalNonBlocking(h.forceKeyCh)
		}
		return err
	case protocol.MessageTypeNetworkFeedback:
		if msg.NetworkFeedback == nil || h.adaptive == nil {
			return nil
		}
		h.adaptive.observeFeedback(*msg.NetworkFeedback)
		if h.status != nil {
			return h.status.emitIfChanged(ctx)
		}
		return nil
	default:
		return nil
	}
}

func (h controlHandler) handleInputControl(ctx context.Context, msg protocol.ControlMessage) error {
	switch msg.Type {
	case protocol.MessageTypeMouse:
		if msg.Mouse == nil {
			return nil
		}
		return callWithTimeout(ctx, cdpInputTimeout, func(c context.Context) error { return h.client.DispatchMouse(c, *msg.Mouse) })
	case protocol.MessageTypeKey:
		if msg.Key == nil {
			return nil
		}
		return callWithTimeout(ctx, cdpInputTimeout, func(c context.Context) error { return h.client.DispatchKey(c, *msg.Key) })
	case protocol.MessageTypePaste:
		if msg.Paste == nil || msg.Paste.Text == "" {
			return nil
		}
		return callWithTimeout(ctx, cdpInputTimeout, func(c context.Context) error { return h.client.InsertText(c, msg.Paste.Text) })
	default:
		return nil
	}
}

func (h controlHandler) handlePageControl(ctx context.Context, msg protocol.ControlMessage) error {
	switch msg.Type {
	case protocol.MessageTypeResize:
		if msg.Resize == nil || msg.Resize.Width <= 0 || msg.Resize.Height <= 0 {
			return nil
		}
		return callWithTimeout(ctx, cdpControlTimeout, func(c context.Context) error { return h.client.SetViewport(c, *msg.Resize) })
	case protocol.MessageTypeNavigate:
		if msg.Navigate == nil {
			return nil
		}
		return callWithTimeout(ctx, cdpControlTimeout, func(c context.Context) error { return handleNavigateControl(c, h.client, *msg.Navigate) })
	case protocol.MessageTypeTab:
		if msg.Tab == nil {
			return nil
		}
		return callWithTimeout(ctx, cdpControlTimeout, func(c context.Context) error { return handleTabControl(c, h.client, *msg.Tab) })
	case protocol.MessageTypeZoom:
		if msg.Zoom == nil {
			return nil
		}
		return callWithTimeout(ctx, cdpControlTimeout, func(c context.Context) error { return h.client.Zoom(c, msg.Zoom.Action) })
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
			if sendWorkspaceState(ctx, sess, state) != nil {
				return
			}
		}
	}
}

func sendWorkspaceState(ctx context.Context, sess transport.Session, state protocol.WorkspaceState) error {
	return sess.SendControl(ctx, protocol.ControlMessage{Type: protocol.MessageTypeWorkspaceState, WorkspaceState: &state})
}

func pumpClipboardEvents(ctx context.Context, sess transport.Session, texts <-chan string) {
	for {
		select {
		case <-ctx.Done():
			return
		case text, ok := <-texts:
			if !ok {
				return
			}
			if text == "" {
				continue
			}
			msg := protocol.ControlMessage{Type: protocol.MessageTypeClipboard, Clipboard: &protocol.ClipboardEvent{Text: text}}
			if sess.SendControl(ctx, msg) != nil {
				return
			}
		}
	}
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
