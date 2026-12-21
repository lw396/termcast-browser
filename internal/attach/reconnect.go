package attach

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/term"
	"github.com/lw396/termcast-browser/internal/transport"
)

const (
	DefaultReconnectInitialDelay = 1 * time.Second
	DefaultReconnectMaxDelay     = 10 * time.Second
	DefaultReconnectTickInterval = 1 * time.Second
	DefaultReconnectDialTimeout  = 10 * time.Second

	reconnectingNowText = "Reconnecting…"
)

var errTransportClosed = errors.New("attach: transport closed")

type ReconnectPolicy struct {
	InitialDelay time.Duration
	MaxDelay     time.Duration
	TickInterval time.Duration
	DialTimeout  time.Duration
}

func (p ReconnectPolicy) normalized() ReconnectPolicy {
	initial := cmp.Or(p.InitialDelay, DefaultReconnectInitialDelay)
	maxDelay := cmp.Or(p.MaxDelay, DefaultReconnectMaxDelay)
	if maxDelay < initial {
		maxDelay = initial
	}
	tick := cmp.Or(p.TickInterval, min(DefaultReconnectTickInterval, initial))
	if tick <= 0 {
		tick = time.Millisecond
	}
	dialTimeout := cmp.Or(p.DialTimeout, DefaultReconnectDialTimeout)
	return ReconnectPolicy{
		InitialDelay: initial,
		MaxDelay:     maxDelay,
		TickInterval: tick,
		DialTimeout:  dialTimeout,
	}
}

func (p ReconnectPolicy) Delay(attempt int) time.Duration {
	norm := p.normalized()
	delay := norm.InitialDelay
	for range max(0, attempt) {
		if delay >= norm.MaxDelay/2 {
			return norm.MaxDelay
		}
		delay *= 2
	}
	return min(delay, norm.MaxDelay)
}

type reconnectedSession struct {
	sw          *transport.SwitchableSession
	hello       protocol.ServerHello
	dec         media.Decoder
	quicUpgrade func(context.Context)
	cancel      context.CancelFunc
}

type reconnectRequest struct {
	viewport   protocol.Viewport
	onUpgraded func()
}

type reconnectFunc func(ctx context.Context, req reconnectRequest) (reconnectedSession, error)

type sessionEndKind uint8

const (
	sessionEndExit sessionEndKind = iota
	sessionEndPreempted
	sessionEndDisconnected
	sessionEndSettingsReconnect
	sessionEndFatal
)

type reconnectAction uint8

const (
	reconnectRetry reconnectAction = iota
	reconnectAbort
)

func (v *viewerRuntime) reconnectLoop(ctx context.Context) bool {
	return v.reconnectLoopWithPrevPage(ctx, v.currentFocusedPageID())
}

func (v *viewerRuntime) reconnectForSettings(ctx context.Context) bool {
	prevPageID := v.currentFocusedPageID()
	policy := v.reconnectPolicy.normalized()
	dialedVP := v.currentViewport()

	next, action := v.dialReconnect(ctx, dialedVP, policy.DialTimeout)
	if action == reconnectAbort {
		return false
	}
	if next != nil {
		v.applyReconnectedSession(ctx, *next, prevPageID, dialedVP)
		v.refreshSettingsModal()
		return true
	}
	return v.reconnectLoopWithPrevPage(ctx, prevPageID)
}

func (v *viewerRuntime) reconnectLoopWithPrevPage(ctx context.Context, prevPageID string) bool {
	v.closeSettingsModalForDisconnect()
	v.exitAddressFocusIfNeeded()
	policy := v.reconnectPolicy.normalized()

	for attempt := 0; ; attempt++ {
		delay := policy.Delay(attempt)
		if v.waitReconnectDelay(ctx, delay, policy.TickInterval) == reconnectAbort {
			return false
		}

		v.toast.showPersistent(reconnectingNowText, true)
		dialedVP := v.currentViewport()
		next, action := v.dialReconnect(ctx, dialedVP, policy.DialTimeout)
		if action == reconnectAbort {
			return false
		}
		if next != nil {
			v.applyReconnectedSession(ctx, *next, prevPageID, dialedVP)
			return true
		}
	}
}

func (v *viewerRuntime) waitReconnectDelay(ctx context.Context, delay, tickInterval time.Duration) reconnectAction {
	deadline := time.Now().Add(delay)
	v.toast.showPersistent(formatReconnectWaitToast(delay), true)

	waitTimer := time.NewTimer(delay)
	defer waitTimer.Stop()
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return reconnectAbort
		case <-waitTimer.C:
			return reconnectRetry
		case <-ticker.C:
			if rem := time.Until(deadline); rem > 0 {
				v.toast.showPersistent(formatReconnectWaitToast(rem), true)
			}
		case ws, ok := <-v.resizeCh:
			if !ok {
				v.resizeCh = nil
				continue
			}
			v.applyWinSize(ws)
		case chunk, ok := <-v.inputChunks:
			if !ok {
				v.inputChunks = nil
				continue
			}
			if action, handled := v.handleReconnectInput(chunk.data, true); handled {
				return action
			}
			if chunk.err != nil {
				v.inputChunks = nil
			}
		}
	}
}

type dialReconnectResult struct {
	next reconnectedSession
	err  error
}

func (v *viewerRuntime) dialReconnect(ctx context.Context, vp protocol.Viewport, timeout time.Duration) (*reconnectedSession, reconnectAction) {
	connCtx, cancelConn := context.WithCancel(ctx)
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	resCh := make(chan dialReconnectResult, 1)
	go func() {
		next, err := v.reconnect(connCtx, reconnectRequest{
			viewport:   vp,
			onUpgraded: v.onQUICUpgraded,
		})
		resCh <- dialReconnectResult{next: next, err: err}
	}()

	for {
		select {
		case res := <-resCh:
			if res.err != nil {
				cancelConn()
				return nil, reconnectRetry
			}
			res.next.cancel = cancelConn
			return &res.next, reconnectRetry
		case <-timer.C:
			cancelConn()
			go drainAbortedDial(resCh)
			return nil, reconnectRetry
		case <-ctx.Done():
			cancelConn()
			go drainAbortedDial(resCh)
			return nil, reconnectAbort
		case ws, ok := <-v.resizeCh:
			if !ok {
				v.resizeCh = nil
				continue
			}
			v.applyWinSize(ws)
		case chunk, ok := <-v.inputChunks:
			if !ok {
				v.inputChunks = nil
				continue
			}
			if action, handled := v.handleReconnectInput(chunk.data, false); handled && action == reconnectAbort {
				cancelConn()
				go drainAbortedDial(resCh)
				return nil, reconnectAbort
			}
			if chunk.err != nil {
				v.inputChunks = nil
			}
		}
	}
}

func drainAbortedDial(resCh <-chan dialReconnectResult) {
	res := <-resCh
	if res.err != nil {
		return
	}
	if res.next.sw != nil {
		_ = res.next.sw.Close()
	}
	if res.next.dec != nil {
		_ = res.next.dec.Close()
	}
}

func (v *viewerRuntime) handleReconnectInput(data []byte, allowRetry bool) (reconnectAction, bool) {
	if len(data) == 0 {
		return reconnectRetry, false
	}
	events, err := v.parser.FeedEvents(data)
	if errors.Is(err, term.ErrExitRequested) {
		v.exitRequested.Store(true)
		return reconnectAbort, true
	}
	if allowRetry && slices.ContainsFunc(events, isRetryNowEvent) {
		return reconnectRetry, true
	}
	return reconnectRetry, false
}

func isRetryNowEvent(ev term.InputEvent) bool {
	if ev.Kind != term.InputEventControl || ev.Control == nil {
		return false
	}
	if ev.Control.Type != protocol.MessageTypeKey || ev.Control.Key == nil {
		return false
	}
	k := ev.Control.Key
	if k.Action != protocol.KeyDown || k.Modifiers != 0 {
		return false
	}
	return k.Key == "r" || k.Key == "R"
}

func (v *viewerRuntime) applyReconnectedSession(ctx context.Context, next reconnectedSession, prevPageID string, dialedVP protocol.Viewport) {
	v.closeSessionCancel()
	v.closeDecoder()
	if v.acceptSession != nil {
		v.acceptSession(next.sw, next.hello)
	}
	v.sess = next.sw
	v.dec = next.dec
	v.quicUpgrade = next.quicUpgrade
	v.sessCancel = next.cancel
	v.preempted.Store(false)
	v.parser.Reset()
	v.metrics.reset()
	v.networkFeedback.reset(next.hello.NetworkFeedback)

	v.pliMu.Lock()
	v.lastPLI = time.Time{}
	v.pliMu.Unlock()

	v.stateMu.Lock()
	v.pendingRestorePageID = prevPageID
	v.lastFrame = nil
	v.lastZoom = 0
	v.settings.transportMode = v.settings.baseTransport
	v.settings.negotiatedCodec = next.hello.Codec
	v.settings.daemonStatus = protocol.SessionStatus{}
	curVP := v.viewport
	v.stateMu.Unlock()

	if curVP.Width > 0 && curVP.Height > 0 && curVP != dialedVP {
		_ = v.sess.SendControl(ctx, protocol.ControlMessage{
			Type:   protocol.MessageTypeResize,
			Resize: &curVP,
		})
	}
	v.toast.clear()
}

func (v *viewerRuntime) maybeRestoreFocusedPage(ctx context.Context, state protocol.WorkspaceState) {
	v.stateMu.Lock()
	restoreID := v.pendingRestorePageID
	v.pendingRestorePageID = ""
	v.stateMu.Unlock()

	if restoreID == "" || state.FocusedPageID == restoreID {
		return
	}
	exists := slices.ContainsFunc(state.Pages, func(p protocol.PageSummary) bool {
		return p.PageID == restoreID
	})
	if !exists {
		return
	}
	_ = v.sendTab(ctx, protocol.TabEvent{
		Action: protocol.TabSelect,
		PageID: restoreID,
	})
}

func formatReconnectWaitToast(rem time.Duration) string {
	secs := max(1, int(math.Ceil(rem.Seconds())))
	return fmt.Sprintf("Reconnecting in %ds (r retry, Ctrl+Q)", secs)
}

func (v *viewerRuntime) closeSessionCancel() {
	if v.sessCancel != nil {
		v.sessCancel()
		v.sessCancel = nil
	}
}

func (v *viewerRuntime) currentFocusedPageID() string {
	v.stateMu.Lock()
	defer v.stateMu.Unlock()
	return v.workspace.FocusedPageID
}

func (v *viewerRuntime) currentViewport() protocol.Viewport {
	v.stateMu.Lock()
	defer v.stateMu.Unlock()
	return v.viewport
}
