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
	minPLIInterval      = 150 * time.Millisecond
	dropRecoverDelay    = 120 * time.Millisecond
	cdpInputTimeout     = 500 * time.Millisecond
	cdpControlTimeout   = 2 * time.Second
)

type sessionStream struct {
	sess             transport.Session
	client           *chrome.Client
	enc              media.Encoder
	captureFormat    chrome.ScreencastFormat
	keyFrameRequests <-chan struct{}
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

	enc, err := d.newSessionEncoder(vs, client)
	if err != nil {
		return err
	}
	defer func() { _ = enc.Close() }()

	var captureFormat chrome.ScreencastFormat
	if d.negotiatedCodec(vs) == media.CodecRaw {
		captureFormat = chrome.ScreencastFormatPNG
	}
	return d.streamSession(ctx, sessionStream{
		sess:             vs.Session,
		client:           client,
		enc:              enc,
		captureFormat:    captureFormat,
		keyFrameRequests: vs.KeyFrameRequests,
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
		Codec:       d.negotiatedCodec(vs),
		Width:       width,
		Height:      height,
		BitrateKbps: media.ViewportBaseBitrateKbps(width, height),
		FFmpegBin:   d.cfg.FFmpegBin,
		HWAccel:     d.cfg.HWAccel,
	})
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

	videoErrCh := make(chan error, 1)
	wg.Go(func() {
		err := pumpCapturedFrames(streamCtx, framePump{
			sess:             stream.sess,
			frames:           frames,
			enc:              stream.enc,
			keyFrameRequests: stream.keyFrameRequests,
			pliRequests:      pliCh,
			bitrateCtrl:      newSessionBitrateController(stream.enc, stream.client),
		})
		videoErrCh <- err
		if err != nil {
			cancel()
		}
	})

	ctrlErr := d.pumpControlMessages(streamCtx, stream.sess, stream.client, pliCh)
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

type framePump struct {
	sess             transport.Session
	frames           <-chan chrome.CapturedFrame
	enc              media.Encoder
	keyFrameRequests <-chan struct{}
	pliRequests      <-chan struct{}
	bitrateCtrl      *media.BitrateController
}

func newSessionBitrateController(enc media.Encoder, client *chrome.Client) *media.BitrateController {
	if _, ok := enc.(media.BitrateSetter); !ok {
		return nil
	}
	var w, h int
	if focused, ok := client.FocusedPage(); ok {
		w, h = focused.Width, focused.Height
	}
	return media.NewBitrateController(media.BitrateConfig{}, w, h)
}

type bitrateFeedback struct {
	ctrl        *media.BitrateController
	setter      media.BitrateSetter
	stats       transport.VideoSendStatsProvider
	prevDropped uint64
}

func newBitrateFeedback(p framePump) *bitrateFeedback {
	if p.bitrateCtrl == nil {
		return nil
	}
	setter, ok := p.enc.(media.BitrateSetter)
	if !ok {
		return nil
	}
	fb := &bitrateFeedback{
		ctrl:   p.bitrateCtrl,
		setter: setter,
	}
	if stats, ok := p.sess.(transport.VideoSendStatsProvider); ok {
		fb.stats = stats
		fb.prevDropped = stats.VideoSendStats().DroppedFrames
	}
	return fb
}

func (f *bitrateFeedback) observe(frame chrome.CapturedFrame, sendDur time.Duration) {
	if f == nil {
		return
	}
	obs := media.SendObservation{
		Width:        frame.Width,
		Height:       frame.Height,
		SendDuration: sendDur,
	}
	if f.stats != nil {
		st := f.stats.VideoSendStats()
		obs.QueuedFrames = st.QueuedFrames
		obs.QueueCapacity = st.QueueCapacity
		if st.DroppedFrames >= f.prevDropped {
			obs.DroppedFrames = st.DroppedFrames - f.prevDropped
		} else {
			obs.DroppedFrames = st.DroppedFrames
		}
		f.prevDropped = st.DroppedFrames
	}
	if target, changed := f.ctrl.Observe(obs); changed {
		f.setter.SetBitrate(target)
	}
}

func pumpCapturedFrames(ctx context.Context, p framePump) error {
	var lastFrame *chrome.CapturedFrame
	var lastPLI time.Time
	feedback := newBitrateFeedback(p)
	prevDropped := currentDroppedVideoFrames(p.sess)
	recoverTimer := time.NewTimer(time.Hour)
	recoverTimer.Stop()
	defer recoverTimer.Stop()
	recoverPending := false

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-p.keyFrameRequests:
			recoverPending = false
			recoverTimer.Stop()
			if err := forceAndReencodeKeyFrame(ctx, p.sess, p.enc, lastFrame); err != nil {
				return err
			}
			prevDropped = currentDroppedVideoFrames(p.sess)
		case <-p.pliRequests:
			if time.Since(lastPLI) < minPLIInterval {
				continue
			}
			lastPLI = time.Now()
			recoverPending = false
			recoverTimer.Stop()
			if err := forceAndReencodeKeyFrame(ctx, p.sess, p.enc, lastFrame); err != nil {
				return err
			}
			prevDropped = currentDroppedVideoFrames(p.sess)
		case <-recoverTimer.C:
			if !recoverPending {
				continue
			}
			recoverPending = false
			if err := forceAndReencodeKeyFrame(ctx, p.sess, p.enc, lastFrame); err != nil {
				return err
			}
			prevDropped = currentDroppedVideoFrames(p.sess)
		case captured, ok := <-p.frames:
			if !ok {
				return nil
			}
			frameCopy := captured
			lastFrame = &frameCopy
			sendDur, err := encodeAndSendFrame(ctx, p.sess, p.enc, captured)
			if err != nil {
				return err
			}
			feedback.observe(captured, sendDur)
			if cur := currentDroppedVideoFrames(p.sess); cur > prevDropped {
				prevDropped = cur
				if !recoverPending {
					recoverPending = true
					recoverTimer.Reset(dropRecoverDelay)
				}
			}
		}
	}
}

func currentDroppedVideoFrames(sess transport.Session) uint64 {
	provider, ok := sess.(transport.VideoSendStatsProvider)
	if !ok {
		return 0
	}
	return provider.VideoSendStats().DroppedFrames
}

func forceAndReencodeKeyFrame(ctx context.Context, sess transport.Session, enc media.Encoder, lastFrame *chrome.CapturedFrame) error {
	if req, ok := enc.(media.KeyFrameRequester); ok {
		req.RequestKeyFrame()
	}
	if lastFrame == nil {
		return nil
	}
	_, err := encodeAndSendFrame(ctx, sess, enc, *lastFrame)
	return err
}

func encodeAndSendFrame(ctx context.Context, sess transport.Session, enc media.Encoder, captured chrome.CapturedFrame) (time.Duration, error) {
	pkt, err := enc.Encode(&media.Frame{
		Width:     captured.Width,
		Height:    captured.Height,
		Stride:    captured.Width * 4,
		Format:    media.PixelFormatRGBA,
		Data:      captured.Data,
		Timestamp: captured.Timestamp,
	})
	if err != nil {
		return 0, err
	}
	sendStart := time.Now()
	err = sess.SendVideo(ctx, transport.VideoPacket{
		Codec:     string(pkt.Codec),
		Data:      pkt.Data,
		Timestamp: pkt.Timestamp,
		KeyFrame:  pkt.KeyFrame,
	})
	return time.Since(sendStart), err
}

func (d *Daemon) pumpControlMessages(ctx context.Context, sess transport.Session, client *chrome.Client, pliCh chan<- struct{}) error {
	for {
		msg, err := sess.RecvControl(ctx)
		if err != nil {
			return err
		}
		if err := d.handleControlMessage(ctx, msg, client, pliCh); err != nil {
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

func (d *Daemon) handleControlMessage(ctx context.Context, msg protocol.ControlMessage, client *chrome.Client, pliCh chan<- struct{}) error {
	switch msg.Type {
	case protocol.MessageTypeMouse:
		if msg.Mouse == nil {
			return nil
		}
		return callWithTimeout(ctx, cdpInputTimeout, func(c context.Context) error { return client.DispatchMouse(c, *msg.Mouse) })
	case protocol.MessageTypeKey:
		if msg.Key == nil {
			return nil
		}
		return callWithTimeout(ctx, cdpInputTimeout, func(c context.Context) error { return client.DispatchKey(c, *msg.Key) })
	case protocol.MessageTypeResize:
		if msg.Resize == nil || msg.Resize.Width <= 0 || msg.Resize.Height <= 0 {
			return nil
		}
		return callWithTimeout(ctx, cdpControlTimeout, func(c context.Context) error { return client.SetViewport(c, *msg.Resize) })
	case protocol.MessageTypeNavigate:
		if msg.Navigate == nil {
			return nil
		}
		return callWithTimeout(ctx, cdpControlTimeout, func(c context.Context) error { return handleNavigateControl(c, client, *msg.Navigate) })
	case protocol.MessageTypeTab:
		if msg.Tab == nil {
			return nil
		}
		return callWithTimeout(ctx, cdpControlTimeout, func(c context.Context) error { return handleTabControl(c, client, *msg.Tab) })
	case protocol.MessageTypeTakeover:
		if msg.Takeover == nil || d.proxy == nil {
			return nil
		}
		return d.proxy.SetAgentPaused(msg.Takeover.Space, msg.Takeover.Paused)
	case protocol.MessageTypePaste:
		if msg.Paste == nil || msg.Paste.Text == "" {
			return nil
		}
		return callWithTimeout(ctx, cdpInputTimeout, func(c context.Context) error { return client.InsertText(c, msg.Paste.Text) })
	case protocol.MessageTypeZoom:
		if msg.Zoom == nil {
			return nil
		}
		return callWithTimeout(ctx, cdpControlTimeout, func(c context.Context) error { return client.Zoom(c, msg.Zoom.Action) })
	case protocol.MessageTypeRequestKeyFrame:
		select {
		case pliCh <- struct{}{}:
		default:
		}
		return nil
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
