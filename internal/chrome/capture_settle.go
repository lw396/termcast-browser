package chrome

import (
	"bytes"
	"context"
	"time"
)

const (
	defaultHiDPISettleDelay = 300 * time.Millisecond
	defaultHiDPIBurstWindow = 60 * time.Millisecond
)

type settleTarget struct {
	sessionID  string
	gen        uint64
	seq        uint64
	prevWidth  int
	delay      time.Duration
	fallback1x *CapturedFrame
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

func (r *captureRunner) handleHiDPIScreencast(ref screencastFrameRef, frame CapturedFrame) bool {
	exp := r.client.expectedUserViewport(ref.sessionID)
	isDownscaled := exp.phys.width > exp.css.width && frame.Width < exp.phys.width-viewportMatchTolerancePx
	if !isDownscaled {
		r.clearSettled()
		r.sendSettleTarget(settleTarget{})
		return true
	}

	if r.holdIfSettled(ref, frame) {
		return false
	}

	r.sendSettleTarget(settleTarget{
		sessionID: ref.sessionID,
		gen:       ref.gen,
		seq:       ref.seq,
		prevWidth: frame.Width,
		delay:     r.opts.HiDPISettleDelay,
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
		sessionID:  ref.sessionID,
		gen:        ref.gen,
		seq:        ref.seq,
		prevWidth:  frame.Width,
		delay:      r.opts.HiDPIBurstWindow,
		fallback1x: &frameCopy,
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
	select {
	case r.settleCh <- target:
	default:
		select {
		case <-r.settleCh:
		default:
		}
		select {
		case r.settleCh <- target:
		default:
		}
	}
}

func (r *captureRunner) markSettledIfCurrent(target settleTarget) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.session != target.sessionID || r.gen != target.gen || r.frameSeq != target.seq {
		return false
	}
	r.settled = true
	r.settledSession = target.sessionID
	r.settledGen = target.gen
	r.burstPending = false
	return true
}

func (r *captureRunner) runHiDPISettleScreenshot(ctx context.Context, cancel context.CancelFunc, target settleTarget) {
	defer cancel()
	frame, err := r.client.captureScreenshotForSession(ctx, target.sessionID)
	if err != nil || frame.Width <= target.prevWidth {
		if target.fallback1x != nil && r.isStillPendingBurst(target) {
			r.clearSettled()
			publishLatest(r.out, *target.fallback1x)
		}
		return
	}
	if !r.markSettledIfCurrent(target) {
		return
	}
	publishLatest(r.out, frame)
}

func (r *captureRunner) isStillPendingBurst(target settleTarget) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.session == target.sessionID && r.gen == target.gen && r.frameSeq == target.seq
}
