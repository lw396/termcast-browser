package attach

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/term"
	"github.com/lw396/termcast-browser/internal/transport"
)

const (
	minViewerPLIInterval     = 200 * time.Millisecond
	modalDiagRefreshInterval = 500 * time.Millisecond
	maxSkipRenderWindow      = 100 * time.Millisecond
)

type viewerRuntime struct {
	sess            transport.Session
	dec             media.Decoder
	renderer        *term.Renderer
	topBar          *term.TopBar
	theme           term.Theme
	toast           *toastController
	parser          *term.InputParser
	inputChunks     <-chan inputChunk
	resizeCh        <-chan term.WinSize
	out             io.Writer
	settings        settingsState
	metrics         *viewerPipelineMetrics
	networkFeedback *networkFeedbackTracker
	quicUpgrade     func(context.Context)
	sessCancel      context.CancelFunc
	reconnect       reconnectFunc
	acceptSession   func(*transport.SwitchableSession, protocol.ServerHello)
	reconnectPolicy ReconnectPolicy
	exitRequested   atomic.Bool
	preempted       atomic.Bool

	renderMu             sync.Mutex
	scaleBuf             []byte
	lastModalDiagRefresh time.Time
	lastModalFPS         float64
	lastModalFrames      uint64

	stateMu              sync.Mutex
	winSize              term.WinSize
	dprOverride          float64
	canvasW              int
	canvasH              int
	viewport             protocol.Viewport
	lastZoom             float64
	workspace            protocol.WorkspaceState
	focusedPage          protocol.PageSummary
	pendingRestorePageID string
	lastFrame            *media.Frame

	pliMu   sync.Mutex
	lastPLI time.Time
}

func (v *viewerRuntime) run(ctx context.Context) error {
	defer v.stopSettingsFeedback()
	defer v.toast.stop()
	defer v.closeSessionCancel()
	defer v.closeDecoder()

	_ = v.topBar.Render()

	for {
		outcome, err := v.runSession(ctx)
		switch outcome {
		case sessionEndExit, sessionEndPreempted:
			return nil
		case sessionEndFatal:
			return err
		case sessionEndSettingsReconnect:
			if v.reconnect == nil || ctx.Err() != nil {
				return nil
			}
			if !v.reconnectForSettings(ctx) {
				return nil
			}
		case sessionEndDisconnected:
			if v.reconnect == nil || ctx.Err() != nil {
				return nil
			}
			if !v.reconnectLoop(ctx) {
				return nil
			}
		}
	}
}

func (v *viewerRuntime) closeDecoder() {
	if v.dec != nil {
		_ = v.dec.Close()
		v.dec = nil
	}
}

func (v *viewerRuntime) workspaceSnapshot() protocol.WorkspaceState {
	v.stateMu.Lock()
	defer v.stateMu.Unlock()
	return v.workspace
}

func (v *viewerRuntime) runSession(ctx context.Context) (sessionEndKind, error) {
	loopCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	videoErrCh := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Go(func() {
		err := v.renderVideoStream(loopCtx)
		videoErrCh <- err
		if err != nil && !errors.Is(err, errTransportClosed) {
			cancel()
		}
	})

	if v.resizeCh != nil {
		wg.Go(func() { v.watchResize(loopCtx) })
	}
	if v.inputChunks != nil {
		wg.Go(func() { v.pumpInput(loopCtx, cancel) })
	}
	if v.quicUpgrade != nil {
		wg.Go(func() { v.quicUpgrade(loopCtx) })
	}
	if notifier, ok := v.sess.(transport.VideoDropNotifier); ok {
		wg.Go(func() { v.watchVideoDrops(loopCtx, notifier.VideoDrops()) })
	}
	if v.networkFeedback.isEnabled() {
		wg.Go(func() { v.networkFeedback.runLoop(loopCtx, v.sess, defaultNetworkFeedbackInterval) })
	}
	wg.Go(func() { v.watchModalDiagnostics(loopCtx) })

	_ = v.pumpControlFromServer(loopCtx)
	cancel()
	_ = v.sess.Close()
	wg.Wait()

	videoErr := <-videoErrCh
	if v.exitRequested.Load() || ctx.Err() != nil {
		return sessionEndExit, nil
	}
	if v.settings.reconnectRequested.Swap(false) {
		return sessionEndSettingsReconnect, nil
	}
	if v.preempted.Load() {
		return sessionEndPreempted, nil
	}
	if videoErr != nil && !errors.Is(videoErr, errTransportClosed) {
		return sessionEndFatal, videoErr
	}
	return sessionEndDisconnected, nil
}

func (v *viewerRuntime) pumpControlFromServer(ctx context.Context) error {
	for {
		msg, err := v.sess.RecvControl(ctx)
		if err != nil {
			return err
		}
		switch msg.Type {
		case protocol.MessageTypeSessionPreempted:
			v.preempted.Store(true)
			return nil
		case protocol.MessageTypeWorkspaceState:
			if msg.WorkspaceState != nil {
				v.applyWorkspaceState(*msg.WorkspaceState)
				v.maybeRestoreFocusedPage(ctx, *msg.WorkspaceState)
			}
		case protocol.MessageTypeSessionStatus:
			if msg.SessionStatus != nil {
				v.applySessionStatus(*msg.SessionStatus)
			}
		case protocol.MessageTypeClipboard:
			if msg.Clipboard != nil && msg.Clipboard.Text != "" {
				v.handleClipboard(msg.Clipboard.Text)
			}
		}
	}
}

func (v *viewerRuntime) handleClipboard(text string) {
	_ = term.WriteClipboardOSC52(v.out, text)
	v.toast.show(copiedToastText, false)
}

func (v *viewerRuntime) applyWorkspaceState(state protocol.WorkspaceState) {
	v.topBar.SetState(state)
	_ = v.topBar.Render()

	nextFocused, _ := state.FocusedPage()

	v.renderMu.Lock()
	v.stateMu.Lock()
	samePage := v.focusedPage.PageID == nextFocused.PageID && nextFocused.PageID != ""
	if v.focusedPage.PageID != "" && v.focusedPage.PageID != nextFocused.PageID {
		v.lastFrame = nil
	}
	zoomToast := v.updateZoomToastLocked(nextFocused, samePage)
	v.workspace = state
	v.focusedPage = nextFocused
	srcW, srcH := 0, 0
	if v.lastFrame != nil {
		srcW, srcH = v.lastFrame.Width, v.lastFrame.Height
	}
	v.parser.SetCanvasTransform(v.currentTransformLocked(srcW, srcH))
	open := v.settings.open
	v.stateMu.Unlock()
	if open {
		v.refreshSettingsModalLocked()
	}
	v.renderMu.Unlock()

	if zoomToast != "" {
		v.toast.show(zoomToast, false)
	}
}

func (v *viewerRuntime) updateZoomToastLocked(next protocol.PageSummary, samePage bool) string {
	if next.Kind != protocol.WorkspaceUser {
		v.lastZoom = 0
		return ""
	}
	nextZoom := cmp.Or(next.Zoom, 1.0)
	prevZoom := v.lastZoom
	v.lastZoom = nextZoom
	if samePage && prevZoom > 0 && math.Abs(nextZoom-prevZoom) > 1e-4 {
		return fmt.Sprintf("Zoom %d%%", int(math.Round(nextZoom*100)))
	}
	return ""
}

func (v *viewerRuntime) syncInputTransform() {
	v.stateMu.Lock()
	v.parser.SetCanvasTransform(v.currentTransformLocked(0, 0))
	v.stateMu.Unlock()
}

func (v *viewerRuntime) currentTransformLocked(srcW, srcH int) term.CanvasTransform {
	if v.canvasW <= 0 || v.canvasH <= 0 {
		return term.CanvasTransform{}
	}
	if v.focusedPage.Kind != protocol.WorkspaceAgent {
		pageW := cmp.Or(v.focusedPage.Width, v.viewport.Width)
		pageH := cmp.Or(v.focusedPage.Height, v.viewport.Height)
		if pageW <= 0 || pageH <= 0 || (pageW == v.canvasW && pageH == v.canvasH) {
			return term.CanvasTransform{}
		}
		return term.CanvasTransform{
			CanvasWidth:  v.canvasW,
			CanvasHeight: v.canvasH,
			ContentW:     v.canvasW,
			ContentH:     v.canvasH,
			PageWidth:    pageW,
			PageHeight:   pageH,
		}
	}
	fw := cmp.Or(srcW, v.focusedPage.Width)
	fh := cmp.Or(srcH, v.focusedPage.Height)
	if fw <= 0 || fh <= 0 {
		return term.CanvasTransform{}
	}
	return term.ComputeAspectFit(term.AspectFitInput{
		SrcW:    fw,
		SrcH:    fh,
		CanvasW: v.canvasW,
		CanvasH: v.canvasH,
		PageW:   cmp.Or(v.focusedPage.Width, fw),
		PageH:   cmp.Or(v.focusedPage.Height, fh),
	})
}

func (v *viewerRuntime) watchResize(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case ws, ok := <-v.resizeCh:
			if !ok {
				v.resizeCh = nil
				return
			}
			vp := v.applyWinSize(ws)
			if vp.Width <= 0 || vp.Height <= 0 {
				continue
			}
			_ = v.sess.SendControl(ctx, protocol.ControlMessage{
				Type:   protocol.MessageTypeResize,
				Resize: &vp,
			})
		}
	}
}

func (v *viewerRuntime) applyWinSize(ws term.WinSize) protocol.Viewport {
	v.topBar.SetWidth(ws.Cols)
	v.parser.SetWinSize(ws)
	cols, rows := ws.CanvasCells(term.TopBarRows)
	v.renderer.SetCanvasCells(cols, rows)
	_ = v.topBar.Render()

	v.stateMu.Lock()
	v.winSize = ws
	dprOverride := v.dprOverride
	v.stateMu.Unlock()

	physW, physH := ws.CanvasPhysicalSize(term.TopBarRows)
	vp := ws.CanvasViewportWithDPR(term.TopBarRows, dprOverride)
	if vp.Width > 0 && vp.Height > 0 {
		v.handleCanvasResize(physW, physH, vp)
	} else {
		v.refreshSettingsModal()
	}
	return vp
}

func (v *viewerRuntime) handleCanvasResize(physW, physH int, vp protocol.Viewport) {
	v.renderMu.Lock()
	defer v.renderMu.Unlock()

	v.stateMu.Lock()
	v.canvasW = cmp.Or(physW, vp.Width)
	v.canvasH = cmp.Or(physH, vp.Height)
	v.viewport = vp
	open := v.settings.open
	var rerender *media.Frame
	srcW, srcH := 0, 0
	isAgent := v.focusedPage.Kind == protocol.WorkspaceAgent
	if v.lastFrame != nil {
		srcW, srcH = v.lastFrame.Width, v.lastFrame.Height
		if isAgent && !open {
			rerender = v.lastFrame
		}
	}
	tr := v.currentTransformLocked(srcW, srcH)
	v.parser.SetCanvasTransform(tr)
	v.stateMu.Unlock()

	if open {
		v.refreshSettingsModalLocked()
		return
	}
	if rerender != nil {
		_ = v.renderFrameWithTransformLocked(rerender, tr, isAgent)
	}
}

func (v *viewerRuntime) watchVideoDrops(ctx context.Context, drops <-chan struct{}) {
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-drops:
			if !ok {
				return
			}
			v.networkFeedback.recordDrop()
			v.maybeSendPLI(ctx, "stream_drop")
		}
	}
}

func (v *viewerRuntime) maybeSendPLI(ctx context.Context, reason string) {
	v.pliMu.Lock()
	if time.Since(v.lastPLI) < minViewerPLIInterval {
		v.pliMu.Unlock()
		return
	}
	v.lastPLI = time.Now()
	v.pliMu.Unlock()

	_ = v.sess.SendControl(ctx, protocol.ControlMessage{
		Type:            protocol.MessageTypeRequestKeyFrame,
		RequestKeyFrame: &protocol.KeyFrameRequest{Reason: reason},
	})
}

func (v *viewerRuntime) pendingVideoFrames() int {
	if p, ok := v.sess.(transport.PendingVideoProvider); ok {
		return p.PendingVideoFrames()
	}
	return 0
}

type decodedVideoResult struct {
	frame       *media.Frame
	recoverable bool
}

func (v *viewerRuntime) renderVideoStream(ctx context.Context) error {
	var (
		lastRenderedAt time.Time
		skippedFrame   *media.Frame
	)
	for {
		pkt, err := v.sess.RecvVideo(ctx)
		if err != nil {
			return errTransportClosed
		}
		v.networkFeedback.recordPacket(pkt, v.pendingVideoFrames())
		res, err := v.decodeVideoPacket(ctx, pkt)
		if err != nil {
			if !res.recoverable {
				return err
			}
			if skippedFrame != nil {
				if rErr := v.renderDecodedFrame(skippedFrame); rErr != nil {
					return rErr
				}
				skippedFrame = nil
				lastRenderedAt = time.Now()
			}
			continue
		}
		if v.shouldSkipStaleRender(lastRenderedAt) {
			v.networkFeedback.recordRenderBacklog(max(1, v.pendingVideoFrames()))
			skippedFrame = res.frame
			v.storeLatestFrame(res.frame)
			continue
		}
		skippedFrame = nil
		if err := v.renderDecodedFrame(res.frame); err != nil {
			return err
		}
		lastRenderedAt = time.Now()
	}
}

func (v *viewerRuntime) decodeVideoPacket(ctx context.Context, pkt transport.VideoPacket) (decodedVideoResult, error) {
	decodeStart := time.Now()
	frame, err := v.dec.Decode(&media.EncodedPacket{
		Codec:     media.Codec(pkt.Codec),
		Data:      pkt.Data,
		Timestamp: pkt.Timestamp,
		KeyFrame:  pkt.KeyFrame,
	})
	decodeDur := time.Since(decodeStart)
	if errors.Is(err, media.ErrAwaitingKeyFrame) {
		v.maybeSendPLI(ctx, "awaiting_keyframe")
		return decodedVideoResult{recoverable: true}, err
	}
	if err != nil {
		codec := media.Codec(pkt.Codec)
		if (codec.IsInterFrame() || codec == media.CodecPNG || codec == media.CodecTile) && ctx.Err() == nil {
			v.maybeSendPLI(ctx, "decode_error")
			return decodedVideoResult{recoverable: true}, err
		}
		return decodedVideoResult{}, err
	}
	v.metrics.recordDecode(pkt.Codec, decodeDur)
	return decodedVideoResult{frame: frame}, nil
}

func (v *viewerRuntime) shouldSkipStaleRender(lastRenderedAt time.Time) bool {
	if lastRenderedAt.IsZero() || v.pendingVideoFrames() <= 0 {
		return false
	}
	return time.Since(lastRenderedAt) < maxSkipRenderWindow
}

func (v *viewerRuntime) storeLatestFrame(frame *media.Frame) {
	v.stateMu.Lock()
	v.lastFrame = frame
	v.stateMu.Unlock()
}

func (v *viewerRuntime) renderDecodedFrame(frame *media.Frame) error {
	v.renderMu.Lock()
	defer v.renderMu.Unlock()

	v.stateMu.Lock()
	v.lastFrame = frame
	isAgent := v.focusedPage.Kind == protocol.WorkspaceAgent
	tr := v.currentTransformLocked(frame.Width, frame.Height)
	v.parser.SetCanvasTransform(tr)
	open := v.settings.open
	v.stateMu.Unlock()

	if open {
		if time.Since(v.lastModalDiagRefresh) >= modalDiagRefreshInterval {
			v.refreshSettingsModalLocked()
		}
		return nil
	}
	renderStart := time.Now()
	err := v.renderFrameWithTransformLocked(frame, tr, isAgent)
	if err == nil {
		v.metrics.recordRender(time.Since(renderStart))
	}
	return err
}

func (v *viewerRuntime) renderFrameWithTransformLocked(frame *media.Frame, tr term.CanvasTransform, scaleToFit bool) error {
	width, height, data := frame.Width, frame.Height, frame.Data
	if scaleToFit && tr.Active() {
		scaled := term.ScaleAspectFitRGBATo(v.scaleBuf, term.RGBAImage{
			Width:  frame.Width,
			Height: frame.Height,
			Data:   frame.Data,
		}, tr)
		aliased := len(scaled.Data) > 0 && len(frame.Data) > 0 && &scaled.Data[0] == &frame.Data[0]
		if !aliased && cap(scaled.Data) >= cap(v.scaleBuf) && len(scaled.Data) == tr.CanvasWidth*tr.CanvasHeight*4 {
			v.scaleBuf = scaled.Data
		}
		width, height, data = scaled.Width, scaled.Height, scaled.Data
	}
	return v.renderer.RenderRGBA(width, height, data)
}
