package chrome

import (
	"context"
	"math"
	"sync"
	"time"
)

const (
	defaultMinFrameInterval         = 33 * time.Millisecond
	defaultInteractiveFrameInterval = 22 * time.Millisecond
	defaultInteractiveBoostWindow   = 500 * time.Millisecond
	minMotionScale                  = 0.5
	fullMotionScale                 = 1.0
	motionScaleEpsilon              = 0.001
)

type CapturePacing struct {
	MinFrameInterval   time.Duration
	AllowInteractBoost bool
	MotionScale        float64
	IdleSettleDelay    time.Duration
}

type capturePacingState struct {
	mu                 sync.Mutex
	active             bool
	minFrameInterval   time.Duration
	allowInteractBoost bool
	motionScale        float64
	prevMotionScale    float64
	idleSettleDelay    time.Duration

	paceWatchers  watcherHub[struct{}]
	scaleWatchers watcherHub[struct{}]
}

func (c *Client) SetCapturePacing(policy CapturePacing) {
	if c == nil {
		return
	}
	nextScale := normalizeMotionScale(policy.MotionScale)

	c.capturePacing.mu.Lock()
	prevScale := normalizeMotionScale(c.capturePacing.motionScale)
	prevInterval := c.capturePacing.minFrameInterval
	prevBoost := c.capturePacing.allowInteractBoost
	wasActive := c.capturePacing.active

	c.capturePacing.active = true
	c.capturePacing.minFrameInterval = policy.MinFrameInterval
	c.capturePacing.allowInteractBoost = policy.AllowInteractBoost
	c.capturePacing.idleSettleDelay = policy.IdleSettleDelay

	scaleChanged := math.Abs(nextScale-prevScale) > motionScaleEpsilon
	if scaleChanged {
		c.capturePacing.prevMotionScale = prevScale
		c.capturePacing.motionScale = nextScale
	} else if !wasActive {
		c.capturePacing.motionScale = nextScale
		c.capturePacing.prevMotionScale = nextScale
	}
	paceChanged := !wasActive || prevInterval != policy.MinFrameInterval || prevBoost != policy.AllowInteractBoost
	c.capturePacing.mu.Unlock()

	if paceChanged {
		c.capturePacing.paceWatchers.publish(struct{}{})
	}
	if scaleChanged {
		c.capturePacing.scaleWatchers.publish(struct{}{})
	}
}

func (c *Client) watchCapturePace() (<-chan struct{}, func()) {
	return c.capturePacing.paceWatchers.subscribe()
}

func (c *Client) watchMotionScale() (<-chan struct{}, func()) {
	return c.capturePacing.scaleWatchers.subscribe()
}

func (c *Client) currentMotionScales() (float64, float64) {
	if c == nil {
		return fullMotionScale, fullMotionScale
	}
	c.capturePacing.mu.Lock()
	defer c.capturePacing.mu.Unlock()
	if !c.capturePacing.active {
		return fullMotionScale, fullMotionScale
	}
	return normalizeMotionScale(c.capturePacing.motionScale), normalizeMotionScale(c.capturePacing.prevMotionScale)
}

func (c *Client) currentMotionScale() float64 {
	cur, _ := c.currentMotionScales()
	return cur
}

func (c *Client) resolveIdleSettleDelay(base time.Duration) time.Duration {
	if c == nil {
		return base
	}
	c.capturePacing.mu.Lock()
	delay := c.capturePacing.idleSettleDelay
	c.capturePacing.mu.Unlock()
	if delay > 0 {
		return delay
	}
	return base
}

func (c *Client) resolveFrameInterval(base time.Duration, now time.Time) time.Duration {
	if c == nil {
		return base
	}
	c.capturePacing.mu.Lock()
	active := c.capturePacing.active
	dynInterval := c.capturePacing.minFrameInterval
	allowBoost := c.capturePacing.allowInteractBoost
	c.capturePacing.mu.Unlock()

	if !active {
		if base > 0 && c.inInteractionBoost(now) {
			return min(base, defaultInteractiveFrameInterval)
		}
		return base
	}

	effective := base
	if dynInterval > 0 {
		effective = dynInterval
	}
	if effective > 0 && allowBoost && c.inInteractionBoost(now) {
		return min(effective, defaultInteractiveFrameInterval)
	}
	return effective
}

func (c *Client) matchesMotionBounds(exp expectedViewport, got pageMetrics) bool {
	if dimsNear(got, exp.phys) || dimsNear(got, exp.css) {
		return true
	}
	return c.isMotionScaledFrame(exp, got)
}

func (c *Client) isMotionScaledFrame(exp expectedViewport, got pageMetrics) bool {
	if exp.phys.width <= 0 || exp.phys.height <= 0 || dimsNear(got, exp.phys) {
		return false
	}
	curScale, prevScale := c.currentMotionScales()
	if curScale < fullMotionScale {
		if cur := scaledScreencastBounds(exp, curScale); cur.width > 0 && dimsNear(got, cur) {
			return true
		}
	}
	if prevScale < fullMotionScale {
		if prev := scaledScreencastBounds(exp, prevScale); prev.width > 0 && dimsNear(got, prev) {
			return true
		}
	}
	return false
}

func (r *captureRunner) applyMotionScale(ctx context.Context) {
	curSession, _ := r.currentSession()
	exp := r.client.expectedUserViewport(curSession)
	if exp.phys.width <= 0 || exp.phys.height <= 0 {
		return
	}
	_ = r.client.restartScreencast(ctx, screencastRestartSpec{
		stopSession:  curSession,
		startSession: curSession,
		format:       r.currentFormat(),
	})
}

func normalizeMotionScale(scale float64) float64 {
	if scale <= 0 || scale >= fullMotionScale {
		return fullMotionScale
	}
	return max(minMotionScale, scale)
}

func scaledScreencastBounds(exp expectedViewport, scale float64) pageMetrics {
	if exp.phys.width <= 0 || exp.phys.height <= 0 {
		return pageMetrics{}
	}
	scale = normalizeMotionScale(scale)
	if scale >= fullMotionScale {
		return exp.phys
	}
	return pageMetrics{
		width:  max(1, int(math.Round(float64(exp.phys.width)*scale))),
		height: max(1, int(math.Round(float64(exp.phys.height)*scale))),
	}
}

type screencastAck struct {
	sessionID string
	frameID   int64
}

type ackPacerConfig struct {
	intervalFn func(time.Time) time.Duration
	now        func() time.Time
	send       func(screencastAck)
}

type ackPacer struct {
	intervalFn func(time.Time) time.Duration
	now        func() time.Time
	send       func(screencastAck)
	wakeCh     chan struct{}

	mu        sync.Mutex
	lastAckAt time.Time
	queue     []screencastAck
	stopped   bool
}

func newAckPacer(cfg ackPacerConfig) *ackPacer {
	nowFn := cfg.now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &ackPacer{
		intervalFn: cfg.intervalFn,
		now:        nowFn,
		send:       cfg.send,
		wakeCh:     make(chan struct{}, 1),
	}
}

func (p *ackPacer) currentInterval(now time.Time) time.Duration {
	if p.intervalFn == nil {
		return 0
	}
	return p.intervalFn(now)
}

func (p *ackPacer) enqueue(ack screencastAck) {
	now := p.now()
	minInterval := p.currentInterval(now)
	if minInterval <= 0 {
		p.send(ack)
		return
	}

	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return
	}
	if len(p.queue) == 0 && (p.lastAckAt.IsZero() || now.Sub(p.lastAckAt) >= minInterval) {
		p.lastAckAt = now
		p.mu.Unlock()
		p.send(ack)
		return
	}

	p.queue = append(p.queue, ack)
	p.mu.Unlock()
	p.wake()
}

func (p *ackPacer) wake() {
	if p == nil {
		return
	}
	select {
	case p.wakeCh <- struct{}{}:
	default:
	}
}

func (p *ackPacer) reset() {
	p.mu.Lock()
	p.lastAckAt = time.Time{}
	p.queue = nil
	p.mu.Unlock()
	p.wake()
}

func (p *ackPacer) run(ctx context.Context) {
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer func() {
		stopTimer(timer)
		p.mu.Lock()
		p.stopped = true
		p.queue = nil
		p.mu.Unlock()
	}()

	armed := false
	for {
		var timerCh <-chan time.Time
		if armed {
			timerCh = timer.C
		}
		select {
		case <-ctx.Done():
			return
		case <-p.wakeCh:
			armed = p.armTimer(timer)
		case <-timerCh:
			if ack, ok := p.popNext(); ok {
				p.send(ack)
			}
			armed = p.armTimer(timer)
		}
	}
}

func (p *ackPacer) armTimer(timer *time.Timer) bool {
	stopTimer(timer)
	now := p.now()
	interval := p.currentInterval(now)
	p.mu.Lock()
	if len(p.queue) == 0 || p.stopped {
		p.mu.Unlock()
		return false
	}
	dueAt := p.lastAckAt.Add(interval)
	wait := max(time.Duration(0), dueAt.Sub(now))
	p.mu.Unlock()
	timer.Reset(wait)
	return true
}

func (p *ackPacer) popNext() (screencastAck, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.queue) == 0 || p.stopped {
		return screencastAck{}, false
	}
	ack := p.queue[0]
	p.queue = p.queue[1:]
	if len(p.queue) == 0 {
		p.queue = nil
	}
	p.lastAckAt = p.now()
	return ack, true
}

func stopTimer(t *time.Timer) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
}

func (c *Client) noteInteraction() {
	if c == nil {
		return
	}
	c.interactionBoostUntil.Store(time.Now().Add(defaultInteractiveBoostWindow).UnixNano())
	c.capturePacing.paceWatchers.publish(struct{}{})
}

func (c *Client) inInteractionBoost(now time.Time) bool {
	if c == nil {
		return false
	}
	until := c.interactionBoostUntil.Load()
	return until > 0 && now.UnixNano() < until
}

func (r *captureRunner) effectiveFrameInterval(now time.Time) time.Duration {
	return r.client.resolveFrameInterval(r.opts.MinFrameInterval, now)
}

func (r *captureRunner) waitDecodePace(ctx context.Context, timer *time.Timer, lastDecoded time.Time) bool {
	if timer == nil || lastDecoded.IsZero() {
		return true
	}
	now := time.Now()
	wait := r.effectiveFrameInterval(now) - now.Sub(lastDecoded)
	if wait <= 0 {
		return true
	}
	stopTimer(timer)
	timer.Reset(wait)
	select {
	case <-ctx.Done():
		return false
	case <-r.client.done:
		return false
	case <-timer.C:
		return true
	}
}

func (r *captureRunner) sendScreencastAck(ack screencastAck) {
	ackCtx, cancel := context.WithTimeout(r.client.clientCtx, cdpOpTimeout)
	defer cancel()
	_ = r.client.sendAsync(ackCtx, cdpRequest{
		Method:    "Page.screencastFrameAck",
		SessionID: ack.sessionID,
		Params:    map[string]any{"sessionId": ack.frameID},
	})
}

func (r *captureRunner) isDuplicateRawBase64(sessionID string, gen uint64, data string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastRawBase64 != "" &&
		r.lastRawSession == sessionID &&
		r.lastRawGen == gen &&
		r.lastRawBase64 == data
}

func (r *captureRunner) recordRawBase64(sessionID string, gen uint64, data string) {
	r.mu.Lock()
	r.lastRawSession = sessionID
	r.lastRawGen = gen
	r.lastRawBase64 = data
	r.mu.Unlock()
}

type latestFrameBox struct {
	mu     sync.Mutex
	has    bool
	latest rawScreencastFrame
	notify chan struct{}
}

func newLatestFrameBox() *latestFrameBox {
	return &latestFrameBox{notify: make(chan struct{}, 1)}
}

func (b *latestFrameBox) put(frame rawScreencastFrame) {
	b.mu.Lock()
	b.latest = frame
	b.has = true
	b.mu.Unlock()

	select {
	case b.notify <- struct{}{}:
	default:
	}
}

func (b *latestFrameBox) take() (rawScreencastFrame, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.has {
		return rawScreencastFrame{}, false
	}
	f := b.latest
	b.has = false
	b.latest = rawScreencastFrame{}
	return f, true
}
