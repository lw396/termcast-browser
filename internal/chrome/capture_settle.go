package chrome

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image/png"
	"time"
)

const (
	defaultHiDPISettleDelay  = 300 * time.Millisecond
	defaultHiDPIBurstWindow  = 60 * time.Millisecond
	defaultIdleLosslessDelay = 200 * time.Millisecond
)

type settleTarget struct {
	sessionID      string
	gen            uint64
	seq            uint64
	prevWidth      int
	delay          time.Duration
	losslessPNG    bool
	requireUpscale bool
	trackSettled   bool
	fallback1x     *CapturedFrame
}

type settleLoopState struct {
	timer  *time.Timer
	active bool
	target settleTarget
	cancel context.CancelFunc
}

func newSettleLoopState() *settleLoopState {
	t := time.NewTimer(time.Hour)
	t.Stop()
	return &settleLoopState{timer: t}
}

func (s *settleLoopState) stop() {
	s.active = false
	s.target = settleTarget{}
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	if !s.timer.Stop() {
		select {
		case <-s.timer.C:
		default:
		}
	}
}

func (s *settleLoopState) schedule(target settleTarget) {
	s.stop()
	if target.sessionID == "" || target.delay <= 0 {
		return
	}
	s.active = true
	s.target = target
	s.timer.Reset(target.delay)
}

func drainChannel[T any](ch chan T) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func (r *captureRunner) isDuplicateScreencast(sessionID string, gen uint64, frame CapturedFrame) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lastFrameSession == sessionID &&
		r.lastFrameGen == gen &&
		r.lastFrameW == frame.Width &&
		r.lastFrameH == frame.Height &&
		bytes.Equal(r.lastFrameData, frame.Data) {
		return true
	}
	r.lastFrameSession = sessionID
	r.lastFrameGen = gen
	r.lastFrameW = frame.Width
	r.lastFrameH = frame.Height
	r.lastFrameData = frame.Data
	return false
}

type screencastFrameRef struct {
	sessionID string
	gen       uint64
	seq       uint64
}

func (r *captureRunner) handleScreencastSettle(ref screencastFrameRef, frame CapturedFrame) bool {
	exp := r.client.expectedUserViewport(ref.sessionID)
	isDownscaled := exp.phys.width > 0 && frame.Width < exp.phys.width-viewportMatchTolerancePx
	idleDelay := r.client.resolveIdleSettleDelay(r.opts.IdleLosslessDelay)
	if !isDownscaled {
		r.clearSettled()
		if r.opts.IdleLossless {
			r.sendSettleTarget(settleTarget{
				sessionID:   ref.sessionID,
				gen:         ref.gen,
				seq:         ref.seq,
				prevWidth:   frame.Width,
				delay:       idleDelay,
				losslessPNG: true,
			})
			return true
		}
		r.sendSettleTarget(settleTarget{})
		return true
	}

	if frame.MotionScaled {
		r.clearSettled()
	} else if r.holdIfSettled(ref, frame) {
		return false
	}

	delay := r.opts.HiDPISettleDelay
	if r.opts.IdleLossless {
		delay = idleDelay
	}
	r.sendSettleTarget(settleTarget{
		sessionID:      ref.sessionID,
		gen:            ref.gen,
		seq:            ref.seq,
		prevWidth:      frame.Width,
		delay:          delay,
		losslessPNG:    r.opts.IdleLossless,
		requireUpscale: !r.opts.IdleLossless,
		trackSettled:   !frame.MotionScaled,
	})
	return true
}

func (r *captureRunner) holdIfSettled(ref screencastFrameRef, frame CapturedFrame) bool {
	r.mu.Lock()
	if !r.settled || r.settledSession != ref.sessionID || r.settledGen != ref.gen {
		r.mu.Unlock()
		return false
	}
	// A second screencast frame within the burst window indicates real scrolling/animation;
	// exit settled mode immediately so streaming frames render without delay.
	if r.burstPending {
		r.settled = false
		r.burstPending = false
		r.mu.Unlock()
		return false
	}
	r.burstPending = true
	r.mu.Unlock()

	frameCopy := frame
	r.sendSettleTarget(settleTarget{
		sessionID:      ref.sessionID,
		gen:            ref.gen,
		seq:            ref.seq,
		prevWidth:      frame.Width,
		delay:          r.opts.HiDPIBurstWindow,
		losslessPNG:    r.opts.IdleLossless,
		requireUpscale: !r.opts.IdleLossless,
		trackSettled:   true,
		fallback1x:     &frameCopy,
	})
	return true
}

func (r *captureRunner) clearSettled() {
	r.mu.Lock()
	r.settled = false
	r.burstPending = false
	r.mu.Unlock()
}

func (r *captureRunner) sendSettleTarget(target settleTarget) {
	if r.settleCh == nil {
		return
	}
	publishLatest(r.settleCh, target)
}

func (r *captureRunner) publishMotionIfCurrent(ref screencastFrameRef, frame CapturedFrame) {
	r.mu.Lock()
	if r.session == ref.sessionID && r.gen == ref.gen && r.frameSeq == ref.seq {
		publishLatest(r.out, frame)
	}
	r.mu.Unlock()
}

func (r *captureRunner) publishFallbackIfCurrent(sessionID string, gen uint64, frame CapturedFrame) {
	r.mu.Lock()
	if r.session == sessionID && r.gen == gen && r.receivedGen != gen {
		r.receivedGen = gen
		publishLatest(r.out, frame)
	}
	r.mu.Unlock()
}

func (r *captureRunner) publishSettledIfCurrent(target settleTarget, frame CapturedFrame) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.session != target.sessionID || r.gen != target.gen || r.frameSeq != target.seq {
		return false
	}
	if target.trackSettled {
		r.settled = true
		r.settledSession = target.sessionID
		r.settledGen = target.gen
		r.burstPending = false
	}
	publishLatest(r.out, frame)
	return true
}

func (r *captureRunner) publishBurstFallbackIfCurrent(target settleTarget) {
	if target.fallback1x == nil {
		return
	}
	r.mu.Lock()
	if r.session == target.sessionID && r.gen == target.gen && r.frameSeq == target.seq {
		r.settled = false
		r.burstPending = false
		publishLatest(r.out, *target.fallback1x)
	}
	r.mu.Unlock()
}

func (r *captureRunner) publishAnchorIfCurrent(sessionID string, gen uint64, frame CapturedFrame) {
	r.mu.Lock()
	if r.session == sessionID && r.gen == gen {
		publishLatest(r.out, frame)
	}
	r.mu.Unlock()
}

func (r *captureRunner) runAnchorScreenshot(ctx context.Context, cancel context.CancelFunc, sessionID string, gen uint64) {
	defer cancel()
	frame, err := r.client.captureScreenshotPNGForSession(ctx, sessionID)
	if err != nil {
		return
	}
	r.publishAnchorIfCurrent(sessionID, gen, frame)
}

func (r *captureRunner) runFallbackScreenshot(ctx context.Context, cancel context.CancelFunc, sessionID string, gen uint64) {
	defer cancel()
	frame, err := r.client.captureScreenshotWithMode(ctx, sessionID, r.opts.IdleLossless)
	if err != nil {
		return
	}
	r.publishFallbackIfCurrent(sessionID, gen, frame)
}

func (r *captureRunner) runSettleScreenshot(ctx context.Context, cancel context.CancelFunc, target settleTarget) {
	defer cancel()
	frame, err := r.client.captureScreenshotWithMode(ctx, target.sessionID, target.losslessPNG)
	if err != nil || (target.requireUpscale && frame.Width <= target.prevWidth) {
		r.publishBurstFallbackIfCurrent(target)
		return
	}
	r.publishSettledIfCurrent(target, frame)
}

func (c *Client) captureScreenshotPNGForSession(ctx context.Context, sessionID string) (CapturedFrame, error) {
	startedAt := time.Now()
	data, err := c.captureScreenshotBase64(ctx, sessionID)
	if err != nil {
		return CapturedFrame{}, err
	}
	frame, err := decodeBase64PNGHeader(data, time.Duration(time.Now().UnixNano()))
	if err != nil {
		return CapturedFrame{}, err
	}
	frame.CapturedAt = startedAt
	return frame, nil
}

func decodeBase64PNGHeader(encoded string, ts time.Duration) (CapturedFrame, error) {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return CapturedFrame{}, fmt.Errorf("chrome: decode base64 png frame: %w", err)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return CapturedFrame{}, fmt.Errorf("chrome: decode png header: %w", err)
	}
	return CapturedFrame{
		Width:        cfg.Width,
		Height:       cfg.Height,
		PNG:          raw,
		SourceFormat: ScreencastFormatPNG,
		Timestamp:    ts,
	}, nil
}

type focusLoopState struct {
	runner         *captureRunner
	timer          *time.Timer
	settle         *settleLoopState
	fallbackCancel context.CancelFunc
	anchorCancel   context.CancelFunc
}

func (s *focusLoopState) cancelPending() {
	s.cancelFallback()
	s.cancelAnchor()
	s.settle.stop()
}

func (s *focusLoopState) cancelFallback() {
	if s.fallbackCancel != nil {
		s.fallbackCancel()
		s.fallbackCancel = nil
	}
}

func (s *focusLoopState) cancelAnchor() {
	if s.anchorCancel != nil {
		s.anchorCancel()
		s.anchorCancel = nil
	}
}

func (s *focusLoopState) handleFocusChange(ctx context.Context, nextSession string) {
	curSession, _ := s.runner.currentSession()
	if nextSession == "" || nextSession == curSession {
		return
	}
	s.cancelPending()
	prevSession := s.runner.swapSession(nextSession)
	baseFormat := s.runner.resetFormatForLifecycle()
	_ = s.runner.client.restartScreencast(ctx, screencastRestartSpec{
		stopSession:  prevSession,
		startSession: nextSession,
		format:       baseFormat,
	})
	s.timer.Reset(s.runner.opts.FirstFrameFallback)
}

func (s *focusLoopState) handleViewportReset(ctx context.Context) {
	s.cancelPending()
	s.runner.bumpGeneration()
	baseFormat := s.runner.resetFormatForLifecycle()
	curSession, _ := s.runner.currentSession()
	_ = s.runner.client.restartScreencast(ctx, screencastRestartSpec{
		stopSession:  curSession,
		startSession: curSession,
		format:       baseFormat,
	})
	s.timer.Reset(s.runner.opts.FirstFrameFallback)
}

func (s *focusLoopState) triggerAnchor(ctx context.Context) {
	if !s.runner.opts.IdleLossless {
		return
	}
	s.cancelAnchor()
	sessionID, gen := s.runner.currentSession()
	shotCtx, cancel := context.WithTimeout(ctx, fallbackScreenshotTimeout)
	s.anchorCancel = cancel
	s.runner.wg.Go(func() { s.runner.runAnchorScreenshot(shotCtx, cancel, sessionID, gen) })
}

func (s *focusLoopState) triggerSettle(ctx context.Context) {
	if !s.settle.active {
		return
	}
	target := s.settle.target
	s.settle.stop()
	shotCtx, cancel := context.WithTimeout(ctx, fallbackScreenshotTimeout)
	s.settle.cancel = cancel
	s.runner.wg.Go(func() { s.runner.runSettleScreenshot(shotCtx, cancel, target) })
}

func (s *focusLoopState) triggerFallback(ctx context.Context) {
	if s.runner.isCurrentReceived() {
		return
	}
	s.cancelFallback()
	sessionID, gen := s.runner.currentSession()
	shotCtx, cancel := context.WithTimeout(ctx, fallbackScreenshotTimeout)
	s.fallbackCancel = cancel
	s.runner.wg.Go(func() { s.runner.runFallbackScreenshot(shotCtx, cancel, sessionID, gen) })
}

func (r *captureRunner) focusAndFallbackLoop(ctx context.Context, sig captureSignals) {
	st := &focusLoopState{
		runner: r,
		timer:  time.NewTimer(r.opts.FirstFrameFallback),
		settle: newSettleLoopState(),
	}
	defer st.timer.Stop()
	defer st.cancelPending()

	formatChanges := r.opts.FormatChanges
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.client.done:
			return
		case nextSession := <-sig.focus:
			st.handleFocusChange(ctx, nextSession)
		case <-sig.viewport:
			st.handleViewportReset(ctx)
		case nextFormat, ok := <-formatChanges:
			if !ok {
				formatChanges = nil
				continue
			}
			r.applyFormatChange(ctx, nextFormat)
		case <-sig.pace:
			r.ackPacer.wake()
		case <-sig.motionScale:
			r.applyMotionScale(ctx)
		case target := <-r.settleCh:
			st.settle.schedule(target)
		case <-r.opts.AnchorRequests:
			st.triggerAnchor(ctx)
		case <-st.settle.timer.C:
			st.triggerSettle(ctx)
		case <-st.timer.C:
			st.triggerFallback(ctx)
		}
	}
}
