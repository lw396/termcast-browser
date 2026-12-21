package attach

import (
	"cmp"
	"context"
	"math"
	"sync"
	"time"

	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/transport"
)

const (
	defaultNetworkFeedbackInterval = 150 * time.Millisecond
	networkFeedbackSendTimeout     = 250 * time.Millisecond
	networkFeedbackFrameBatch      = 6
	networkFeedbackMaxInterFrame   = 500 * time.Millisecond
)

type networkFeedbackTracker struct {
	mu     sync.Mutex
	now    func() time.Time
	wakeCh chan struct{}

	enabled        bool
	sentFirst      bool
	bytesReceived  uint64
	framesReceived uint32
	framesDropped  uint32
	renderBacklog  int
	firstArrivedAt time.Time
	lastReportAt   time.Time
	lastEchoTS     time.Duration
	lastEchoAt     time.Time

	hasPrev      bool
	prevSendTS   time.Duration
	prevRecvAt   time.Time
	sendDeltaSum time.Duration
	recvDeltaSum time.Duration
}

func newNetworkFeedbackTracker(enabled bool, now func() time.Time) *networkFeedbackTracker {
	if now == nil {
		now = time.Now
	}
	return &networkFeedbackTracker{
		now:     now,
		wakeCh:  make(chan struct{}, 1),
		enabled: enabled,
	}
}

func (t *networkFeedbackTracker) wake() <-chan struct{} {
	return t.wakeCh
}

func (t *networkFeedbackTracker) isEnabled() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.enabled
}

func (t *networkFeedbackTracker) recordPacket(pkt transport.VideoPacket, pendingFrames int) {
	if t == nil {
		return
	}
	t.mu.Lock()
	if !t.enabled {
		t.mu.Unlock()
		return
	}
	now := t.now()
	arrivedAt := pkt.ReceivedAt
	if arrivedAt.IsZero() {
		arrivedAt = now
	}
	t.accumulateDeltasLocked(pkt.Timestamp, arrivedAt)
	t.bytesReceived += uint64(len(pkt.Data))
	t.framesReceived++
	if t.firstArrivedAt.IsZero() {
		t.firstArrivedAt = arrivedAt
	}
	if pkt.Timestamp > 0 {
		t.lastEchoTS = pkt.Timestamp
		t.lastEchoAt = arrivedAt
	}
	if pendingFrames > t.renderBacklog {
		t.renderBacklog = pendingFrames
	}
	shouldWake := !t.sentFirst || t.framesReceived >= networkFeedbackFrameBatch
	t.mu.Unlock()

	if shouldWake {
		t.signalWake()
	}
}

func (t *networkFeedbackTracker) accumulateDeltasLocked(sendTS time.Duration, now time.Time) {
	if sendTS <= 0 {
		t.hasPrev = false
		return
	}
	if t.hasPrev && sendTS >= t.prevSendTS {
		sendDelta := sendTS - t.prevSendTS
		recvDelta := now.Sub(t.prevRecvAt)
		if sendDelta <= networkFeedbackMaxInterFrame && recvDelta >= 0 {
			t.sendDeltaSum += sendDelta
			t.recvDeltaSum += recvDelta
		}
	}
	t.hasPrev = true
	t.prevSendTS = sendTS
	t.prevRecvAt = now
}

func (t *networkFeedbackTracker) recordDrop() {
	if t == nil {
		return
	}
	t.mu.Lock()
	if !t.enabled {
		t.mu.Unlock()
		return
	}
	t.framesDropped++
	t.mu.Unlock()
	t.signalWake()
}

func (t *networkFeedbackTracker) recordRenderBacklog(pending int) {
	if t == nil || pending <= 0 {
		return
	}
	t.mu.Lock()
	if t.enabled && pending > t.renderBacklog {
		t.renderBacklog = pending
	}
	t.mu.Unlock()
}

func (t *networkFeedbackTracker) reset(enabled bool) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.enabled = enabled
	t.sentFirst = false
	t.bytesReceived = 0
	t.framesReceived = 0
	t.framesDropped = 0
	t.renderBacklog = 0
	t.firstArrivedAt = time.Time{}
	t.lastReportAt = time.Time{}
	t.lastEchoTS = 0
	t.lastEchoAt = time.Time{}
	t.hasPrev = false
	t.prevSendTS = 0
	t.prevRecvAt = time.Time{}
	t.sendDeltaSum = 0
	t.recvDeltaSum = 0
	t.mu.Unlock()
}

func (t *networkFeedbackTracker) snapshotAndReset() (protocol.NetworkFeedback, bool) {
	if t == nil {
		return protocol.NetworkFeedback{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	if !t.enabled || (t.framesReceived == 0 && t.framesDropped == 0) {
		return protocol.NetworkFeedback{}, false
	}
	now := t.now()
	fb := protocol.NetworkFeedback{
		EchoTimestampNs: int64(t.lastEchoTS),
		HoldTimeMs:      roundFeedbackMs(t.holdDurationLocked(now)),
		BytesReceived:   t.bytesReceived,
		FramesReceived:  t.framesReceived,
		WindowMs:        roundFeedbackMs(t.windowDurationLocked(now)),
		RecvDeltaMs:     roundFeedbackMs(t.recvDeltaSum),
		SendDeltaMs:     roundFeedbackMs(t.sendDeltaSum),
		RenderBacklog:   t.renderBacklog,
		FramesDropped:   t.framesDropped,
	}

	t.bytesReceived = 0
	t.framesReceived = 0
	t.framesDropped = 0
	t.renderBacklog = 0
	t.firstArrivedAt = time.Time{}
	t.lastEchoTS = 0
	t.lastEchoAt = time.Time{}
	t.sendDeltaSum = 0
	t.recvDeltaSum = 0
	t.sentFirst = true
	t.lastReportAt = now
	return fb, true
}

func (t *networkFeedbackTracker) holdDurationLocked(now time.Time) time.Duration {
	if t.lastEchoTS <= 0 || t.lastEchoAt.IsZero() {
		return 0
	}
	if hold := now.Sub(t.lastEchoAt); hold > 0 {
		return hold
	}
	return 0
}

func (t *networkFeedbackTracker) windowDurationLocked(now time.Time) time.Duration {
	if !t.lastReportAt.IsZero() {
		if d := now.Sub(t.lastReportAt); d > 0 && d <= 2*defaultNetworkFeedbackInterval {
			return d
		}
	}
	if !t.firstArrivedAt.IsZero() && !t.lastEchoAt.IsZero() && t.lastEchoAt.After(t.firstArrivedAt) {
		return t.lastEchoAt.Sub(t.firstArrivedAt)
	}
	return 0
}

func (t *networkFeedbackTracker) signalWake() {
	select {
	case t.wakeCh <- struct{}{}:
	default:
	}
}

func (t *networkFeedbackTracker) runLoop(ctx context.Context, sess transport.Session, interval time.Duration) {
	if t == nil || sess == nil || !t.isEnabled() {
		return
	}
	ticker := time.NewTicker(cmp.Or(interval, defaultNetworkFeedbackInterval))
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.wakeCh:
			t.emitOnce(ctx, sess)
		case <-ticker.C:
			t.emitOnce(ctx, sess)
		}
	}
}

func (t *networkFeedbackTracker) emitOnce(ctx context.Context, sess transport.Session) {
	fb, ok := t.snapshotAndReset()
	if !ok {
		return
	}
	sendCtx, cancel := context.WithTimeout(ctx, networkFeedbackSendTimeout)
	_ = sess.SendControl(sendCtx, protocol.ControlMessage{
		Type:            protocol.MessageTypeNetworkFeedback,
		NetworkFeedback: &fb,
	})
	cancel()
}

func roundFeedbackMs(d time.Duration) float64 {
	if d <= 0 {
		return 0
	}
	return math.Round(float64(d)/float64(time.Millisecond)*100) / 100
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
