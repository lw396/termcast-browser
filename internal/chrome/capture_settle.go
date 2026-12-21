package chrome

import (
	"context"
	"time"
)

const defaultHiDPISettleDelay = 250 * time.Millisecond

type settleTarget struct {
	sessionID string
	gen       uint64
	seq       uint64
	prevWidth int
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

func (s *settleLoopState) schedule(target settleTarget, delay time.Duration) {
	s.stop()
	if target.sessionID == "" {
		return
	}
	s.active = true
	s.target = target
	s.timer.Reset(delay)
}

func (r *captureRunner) maybeScheduleHiDPISettle(target settleTarget) {
	if r.settleCh == nil || target.sessionID == "" {
		return
	}
	exp := r.client.expectedUserViewport(target.sessionID)
	needsSharpen := exp.phys.width > exp.css.width && target.prevWidth < exp.phys.width-viewportMatchTolerancePx
	if !needsSharpen {
		target = settleTarget{}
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

func (r *captureRunner) canPublishSettle(target settleTarget) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.session == target.sessionID && r.gen == target.gen && r.frameSeq == target.seq
}

func (r *captureRunner) runHiDPISettleScreenshot(ctx context.Context, cancel context.CancelFunc, target settleTarget) {
	defer cancel()
	frame, err := r.client.captureScreenshotForSession(ctx, target.sessionID)
	if err != nil || frame.Width <= target.prevWidth || !r.canPublishSettle(target) {
		return
	}
	publishLatest(r.out, frame)
}
