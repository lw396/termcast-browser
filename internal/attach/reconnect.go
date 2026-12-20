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
	sess        transport.Session
	dec         media.Decoder
	quicUpgrade func(context.Context)
	cancel      context.CancelFunc
}

type reconnectFunc func(ctx context.Context, vp protocol.Viewport) (reconnectedSession, error)

type sessionEndKind uint8

const (
	sessionEndExit sessionEndKind = iota
	sessionEndPreempted
	sessionEndDisconnected
	sessionEndFatal
)

type reconnectAction uint8

const (
	reconnectRetry reconnectAction = iota
	reconnectAbort
)

func (v *viewerRuntime) run(ctx context.Context) error {
	defer v.stopToast()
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

func (v *viewerRuntime) reconnectLoop(ctx context.Context) bool {
	prevPageID := v.currentFocusedPageID()
	v.exitAddressFocusIfNeeded()
	policy := v.reconnectPolicy.normalized()

	for attempt := 0; ; attempt++ {
		delay := policy.Delay(attempt)
		if v.waitReconnectDelay(ctx, delay, policy.TickInterval) == reconnectAbort {
			return false
		}

		v.showPersistentToast(reconnectingNowText, true)
		next, action := v.dialReconnect(ctx, policy.DialTimeout)
		if action == reconnectAbort {
			return false
		}
		if next != nil {
			v.applyReconnectedSession(*next, prevPageID)
			return true
		}
	}
}

func (v *viewerRuntime) waitReconnectDelay(ctx context.Context, delay, tickInterval time.Duration) reconnectAction {
	deadline := time.Now().Add(delay)
	v.showPersistentToast(formatReconnectWaitToast(delay), true)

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
				v.showPersistentToast(formatReconnectWaitToast(rem), true)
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

func (v *viewerRuntime) dialReconnect(ctx context.Context, timeout time.Duration) (*reconnectedSession, reconnectAction) {
	connCtx, cancelConn := context.WithCancel(ctx)
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	resCh := make(chan dialReconnectResult, 1)
	vp := v.currentViewport()
	go func() {
		next, err := v.reconnect(connCtx, vp)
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
			drainAbortedDial(resCh)
			return nil, reconnectRetry
		case <-ctx.Done():
			cancelConn()
			drainAbortedDial(resCh)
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
				drainAbortedDial(resCh)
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
	if res.next.sess != nil {
		_ = res.next.sess.Close()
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

func (v *viewerRuntime) applyReconnectedSession(next reconnectedSession, prevPageID string) {
	v.closeSessionCancel()
	v.closeDecoder()
	v.sess = next.sess
	v.dec = next.dec
	v.quicUpgrade = next.quicUpgrade
	v.sessCancel = next.cancel
	v.preempted.Store(false)

	v.pliMu.Lock()
	v.lastPLI = time.Time{}
	v.pliMu.Unlock()

	v.stateMu.Lock()
	v.pendingRestorePageID = prevPageID
	v.lastFrame = nil
	v.stateMu.Unlock()

	v.clearToast()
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

func (v *viewerRuntime) showPersistentToast(text string, alert bool) {
	v.toastMu.Lock()
	defer v.toastMu.Unlock()
	if v.toastStopped {
		return
	}
	v.cancelCtrlCQuitHintLocked()
	v.toastSeq++
	if v.toastTimer != nil {
		v.toastTimer.Stop()
		v.toastTimer = nil
	}
	v.topBar.SetToast(text, alert)
	_ = v.topBar.Render()
}

func (v *viewerRuntime) clearToast() {
	v.toastMu.Lock()
	defer v.toastMu.Unlock()
	if v.toastStopped {
		return
	}
	v.toastSeq++
	if v.toastTimer != nil {
		v.toastTimer.Stop()
		v.toastTimer = nil
	}
	v.topBar.ClearToast()
	_ = v.topBar.Render()
}
