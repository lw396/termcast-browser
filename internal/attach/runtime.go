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
	defaultToastDuration = 2500 * time.Millisecond
	ctrlCQuitHintDelay   = 150 * time.Millisecond
	minViewerPLIInterval = 200 * time.Millisecond
	quitHintToastText    = "Ctrl+Q to quit"
	copiedToastText      = "Copied"
)

type viewerRuntime struct {
	sess            transport.Session
	dec             media.Decoder
	renderer        *term.Renderer
	topBar          *term.TopBar
	parser          *term.InputParser
	inputChunks     <-chan inputChunk
	resizeCh        <-chan term.WinSize
	out             io.Writer
	dprOverride     float64
	quicUpgrade     func(context.Context)
	sessCancel      context.CancelFunc
	reconnect       reconnectFunc
	reconnectPolicy ReconnectPolicy
	exitRequested   atomic.Bool
	preempted       atomic.Bool

	stateMu              sync.Mutex
	canvasW              int
	canvasH              int
	viewport             protocol.Viewport
	lastZoom             float64
	workspace            protocol.WorkspaceState
	focusedPage          protocol.PageSummary
	pendingRestorePageID string
	lastFrame            *media.Frame
	renderMu             sync.Mutex

	pliMu   sync.Mutex
	lastPLI time.Time

	toastMu        sync.Mutex
	toastTimer     *time.Timer
	toastSeq       uint64
	ctrlCHintTimer *time.Timer
	ctrlCHintSeq   uint64
	toastStopped   bool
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

	ctrlErr := v.pumpControlFromServer(loopCtx)
	cancel()
	_ = v.sess.Close()
	wg.Wait()

	if v.exitRequested.Load() || ctx.Err() != nil {
		return sessionEndExit, nil
	}
	if v.preempted.Load() {
		return sessionEndPreempted, nil
	}
	if videoErr := <-videoErrCh; videoErr != nil && !errors.Is(videoErr, errTransportClosed) && !isExpectedClose(ctx, videoErr) {
		return sessionEndFatal, videoErr
	}
	if ctrlErr == nil {
		return sessionEndExit, nil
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
		case protocol.MessageTypeClipboard:
			if msg.Clipboard != nil && msg.Clipboard.Text != "" {
				v.handleClipboard(msg.Clipboard.Text)
			}
		}
	}
}

func (v *viewerRuntime) handleClipboard(text string) {
	_ = term.WriteClipboardOSC52(v.out, text)
	v.showToast(copiedToastText, false)
}

func (v *viewerRuntime) applyWorkspaceState(state protocol.WorkspaceState) {
	v.topBar.SetState(state)
	_ = v.topBar.Render()

	nextFocused, _ := state.FocusedPage()

	v.stateMu.Lock()
	samePage := v.focusedPage.PageID == nextFocused.PageID && nextFocused.PageID != ""
	if v.focusedPage.PageID != nextFocused.PageID {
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
	v.stateMu.Unlock()

	if zoomToast != "" {
		v.showToast(zoomToast, false)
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
	physW, physH := ws.CanvasPhysicalSize(term.TopBarRows)
	vp := ws.CanvasViewportWithDPR(term.TopBarRows, v.dprOverride)
	if vp.Width > 0 && vp.Height > 0 {
		v.handleCanvasResize(physW, physH, vp)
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
	var rerender *media.Frame
	srcW, srcH := 0, 0
	isAgent := v.focusedPage.Kind == protocol.WorkspaceAgent
	if v.lastFrame != nil {
		srcW, srcH = v.lastFrame.Width, v.lastFrame.Height
		if isAgent {
			rerender = v.lastFrame
		}
	}
	tr := v.currentTransformLocked(srcW, srcH)
	v.parser.SetCanvasTransform(tr)
	v.stateMu.Unlock()

	if rerender != nil {
		_ = v.renderFrameWithTransform(rerender, tr, isAgent)
	}
}

func (v *viewerRuntime) showToast(text string, alert bool) {
	v.toastMu.Lock()
	defer v.toastMu.Unlock()
	v.showToastLocked(text, alert)
}

func (v *viewerRuntime) showToastLocked(text string, alert bool) {
	if v.toastStopped {
		return
	}
	v.cancelCtrlCQuitHintLocked()
	v.toastSeq++
	seq := v.toastSeq
	if v.toastTimer != nil {
		v.toastTimer.Stop()
	}
	v.topBar.SetToast(text, alert)
	_ = v.topBar.Render()
	v.toastTimer = time.AfterFunc(defaultToastDuration, func() {
		v.clearToastIfCurrent(seq)
	})
}

func (v *viewerRuntime) scheduleCtrlCQuitHint() {
	v.toastMu.Lock()
	defer v.toastMu.Unlock()
	if v.toastStopped {
		return
	}
	v.cancelCtrlCQuitHintLocked()
	seq := v.ctrlCHintSeq
	v.ctrlCHintTimer = time.AfterFunc(ctrlCQuitHintDelay, func() {
		v.showQuitHintIfCurrent(seq)
	})
}

func (v *viewerRuntime) showQuitHintIfCurrent(seq uint64) {
	v.toastMu.Lock()
	defer v.toastMu.Unlock()
	if v.toastStopped || v.ctrlCHintSeq != seq {
		return
	}
	v.showToastLocked(quitHintToastText, true)
}

func (v *viewerRuntime) cancelCtrlCQuitHintLocked() {
	v.ctrlCHintSeq++
	if v.ctrlCHintTimer != nil {
		v.ctrlCHintTimer.Stop()
		v.ctrlCHintTimer = nil
	}
}

func (v *viewerRuntime) clearToastIfCurrent(seq uint64) {
	v.toastMu.Lock()
	defer v.toastMu.Unlock()
	if v.toastStopped || v.toastSeq != seq {
		return
	}
	v.topBar.ClearToast()
	_ = v.topBar.Render()
}

func (v *viewerRuntime) stopToast() {
	v.toastMu.Lock()
	v.toastStopped = true
	v.cancelCtrlCQuitHintLocked()
	if v.toastTimer != nil {
		v.toastTimer.Stop()
		v.toastTimer = nil
	}
	v.toastMu.Unlock()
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

func (v *viewerRuntime) renderVideoStream(ctx context.Context) error {
	for {
		pkt, err := v.sess.RecvVideo(ctx)
		if err != nil {
			return errTransportClosed
		}
		frame, err := v.dec.Decode(&media.EncodedPacket{
			Codec:     media.Codec(pkt.Codec),
			Data:      pkt.Data,
			Timestamp: pkt.Timestamp,
			KeyFrame:  pkt.KeyFrame,
		})
		if errors.Is(err, media.ErrAwaitingKeyFrame) {
			v.maybeSendPLI(ctx, "awaiting_keyframe")
			continue
		}
		if err != nil {
			if media.Codec(pkt.Codec) != media.CodecRaw && ctx.Err() == nil {
				v.maybeSendPLI(ctx, "decode_error")
				continue
			}
			return err
		}
		if err := v.renderDecodedFrame(frame); err != nil {
			return err
		}
	}
}

func (v *viewerRuntime) renderDecodedFrame(frame *media.Frame) error {
	v.renderMu.Lock()
	defer v.renderMu.Unlock()

	v.stateMu.Lock()
	v.lastFrame = frame
	isAgent := v.focusedPage.Kind == protocol.WorkspaceAgent
	tr := v.currentTransformLocked(frame.Width, frame.Height)
	v.parser.SetCanvasTransform(tr)
	v.stateMu.Unlock()

	return v.renderFrameWithTransform(frame, tr, isAgent)
}

func (v *viewerRuntime) renderFrameWithTransform(frame *media.Frame, tr term.CanvasTransform, scaleToFit bool) error {
	width, height, data := frame.Width, frame.Height, frame.Data
	if scaleToFit && tr.Active() {
		scaled := term.ScaleAspectFitRGBA(term.RGBAImage{
			Width:  frame.Width,
			Height: frame.Height,
			Data:   frame.Data,
		}, tr)
		width, height, data = scaled.Width, scaled.Height, scaled.Data
	}
	return v.renderer.RenderRGBA(width, height, data)
}

func isExpectedClose(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return true
	}
	return errors.Is(err, io.EOF) || errors.Is(err, transport.ErrSessionClosed) || errors.Is(err, context.Canceled)
}
