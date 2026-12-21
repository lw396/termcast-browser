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
	sess             transport.Session
	client           *chrome.Client
	enc              media.Encoder
	bitrateCtrl      *media.BitrateController
	status           *sessionStatusTracker
	captureFormat    chrome.ScreencastFormat
	keyFrameRequests <-chan struct{}
}

func (d *Daemon) serveBrowserSession(ctx context.Context, vs *ViewingSession) error {
	for {
		restarted := d.browser.Changed()
		d.syncProxyUpstream()
		err := d.attachAndStream(ctx, vs, d.browser.Endpoint())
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
		return fmt.Errorf("%w: %w", errBrowserDisconnected, err)
	}
	defer func() { _ = client.Close() }()

	if err := applyInitialViewport(ctx, client, vs.ClientHello.Viewport); err != nil {
		return fmt.Errorf("%w: %w", errBrowserDisconnected, err)
	}
	state := client.WorkspaceState()
	d.setLastFocusedPage(state.FocusedPageID)
	if err := sendWorkspaceState(ctx, vs.Session, state); err != nil {
		return err
	}

	stream, err := d.prepareSessionStream(ctx, vs, client)
	if err != nil {
		return err
	}
	defer func() { _ = stream.enc.Close() }()
	return d.streamSession(ctx, stream)
}

func (d *Daemon) prepareSessionStream(ctx context.Context, vs *ViewingSession, client *chrome.Client) (sessionStream, error) {
	width, height := resolveInitialVideoSize(vs, client)
	codec := d.negotiatedCodec(vs)
	initialQuality, err := media.ParseQualityPreset(vs.ClientHello.Quality)
	if err != nil {
		initialQuality = media.QualityBalanced
	}

	enc, err := d.newSessionEncoder(sessionEncoderSpec{
		codec:   codec,
		width:   width,
		height:  height,
		quality: initialQuality,
	})
	if err != nil {
		return sessionStream{}, err
	}

	bitrateCtrl := newSessionBitrateController(enc, bitrateInit{
		width:   width,
		height:  height,
		quality: initialQuality,
	})
	status := newSessionStatusTracker(sessionStatusSpec{
		sess:         vs.Session,
		codec:        codec,
		enc:          enc,
		bitrateCtrl:  bitrateCtrl,
		quality:      initialQuality,
		cdpProxyAddr: d.CDPProxyAddr(),
		profileDir:   d.cfg.UserDataDir,
	})
	if err := status.emitInitial(ctx); err != nil {
		_ = enc.Close()
		return sessionStream{}, err
	}

	var captureFormat chrome.ScreencastFormat
	if codec == media.CodecRaw {
		captureFormat = chrome.ScreencastFormatPNG
	}
	return sessionStream{
		sess:             vs.Session,
		client:           client,
		enc:              enc,
		bitrateCtrl:      bitrateCtrl,
		status:           status,
		captureFormat:    captureFormat,
		keyFrameRequests: vs.KeyFrameRequests,
	}, nil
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

func (d *Daemon) streamSession(ctx context.Context, stream sessionStream) error {
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	frames, err := stream.client.StartCaptureWithOptions(streamCtx, chrome.CaptureOptions{
		Format: stream.captureFormat,
	})
	if err != nil {
		return fmt.Errorf("%w: %w", errBrowserDisconnected, err)
	}

	clipboardCh, err := stream.client.StartClipboard(streamCtx)
	if err != nil {
		return fmt.Errorf("%w: %w", errBrowserDisconnected, err)
	}

	stateCh, unsubState := stream.client.WatchState()
	defer unsubState()

	pliCh := make(chan struct{}, 1)
	var browserDropped atomic.Bool
	var wg sync.WaitGroup
	wg.Go(func() { watchBrowserDrop(streamCtx, stream.client.Done(), &browserDropped, cancel) })
	wg.Go(func() { d.pumpWorkspaceStates(streamCtx, stream.sess, stateCh) })
	wg.Go(func() { pumpClipboardEvents(streamCtx, stream.sess, clipboardCh) })

	var onStatusCheck func(context.Context) error
	if stream.status != nil {
		onStatusCheck = stream.status.emitIfChanged
	}

	videoErrCh := make(chan error, 1)
	wg.Go(func() {
		defer cancel()
		videoErrCh <- pumpCapturedFrames(streamCtx, framePump{
			sess:             stream.sess,
			frames:           frames,
			enc:              stream.enc,
			keyFrameRequests: stream.keyFrameRequests,
			pliRequests:      pliCh,
			bitrateCtrl:      stream.bitrateCtrl,
			onStatusCheck:    onStatusCheck,
		})
	})

	ctrlErr := d.pumpControlMessages(streamCtx, stream.sess, controlHandler{
		client: stream.client,
		pliCh:  pliCh,
		status: stream.status,
	})
	cancel()
	wg.Wait()

	if browserDropped.Load() && ctx.Err() == nil {
		return errBrowserDisconnected
	}
	select {
	case <-stream.client.Done():
		if ctx.Err() == nil {
			return errBrowserDisconnected
		}
	default:
	}
	if errors.Is(ctrlErr, errBrowserDisconnected) && ctx.Err() == nil {
		return ctrlErr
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

type controlHandler struct {
	client *chrome.Client
	pliCh  chan<- struct{}
	status *sessionStatusTracker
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
	case protocol.MessageTypeTakeover:
		if msg.Takeover == nil {
			return nil
		}
		return h.client.SetAgentPaused(msg.Takeover.Space, msg.Takeover.Paused)
	case protocol.MessageTypePaste:
		if msg.Paste == nil || msg.Paste.Text == "" {
			return nil
		}
		return callWithTimeout(ctx, cdpInputTimeout, func(c context.Context) error { return h.client.InsertText(c, msg.Paste.Text) })
	case protocol.MessageTypeZoom:
		if msg.Zoom == nil {
			return nil
		}
		return callWithTimeout(ctx, cdpControlTimeout, func(c context.Context) error { return h.client.Zoom(c, msg.Zoom.Action) })
	case protocol.MessageTypeRequestKeyFrame:
		select {
		case h.pliCh <- struct{}{}:
		default:
		}
		return nil
	case protocol.MessageTypeStreamSettings:
		if msg.StreamSettings == nil || h.status == nil {
			return nil
		}
		return h.status.applyStreamSettings(ctx, *msg.StreamSettings)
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

func sendWorkspaceState(ctx context.Context, sess transport.Session, state protocol.WorkspaceState) error {
	return sess.SendControl(ctx, protocol.ControlMessage{
		Type:           protocol.MessageTypeWorkspaceState,
		WorkspaceState: &state,
	})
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
			if err := sess.SendControl(ctx, protocol.ControlMessage{
				Type:      protocol.MessageTypeClipboard,
				Clipboard: &protocol.ClipboardEvent{Text: text},
			}); err != nil {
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
