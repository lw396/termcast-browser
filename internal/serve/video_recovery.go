package serve

import (
	"cmp"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
)

const (
	// Strictly shorter than the Viewer's minViewerPLIInterval (200ms) so in-flight
	// duplicates right after a fresh keyframe are suppressed while genuine retries recover immediately.
	defaultMinPLIInterval   = 160 * time.Millisecond
	defaultDropRecoverDelay = 120 * time.Millisecond
)

type recoveryDecision int

const (
	recoverySuppressed recoveryDecision = iota
	recoveryNow
)

type recoveryConfig struct {
	now              func() time.Time
	minPLIInterval   time.Duration
	dropRecoverDelay time.Duration
}

type videoRecoveryState struct {
	now              func() time.Time
	minPLIInterval   time.Duration
	dropRecoverDelay time.Duration

	lastKeyFrameAt time.Time
	lastLosslessAt time.Time
	keyFrameArmed  bool

	timer         *time.Timer
	pending       bool
	pendingFireAt time.Time
}

func newVideoRecoveryState(cfg recoveryConfig) *videoRecoveryState {
	nowFn := cfg.now
	if nowFn == nil {
		nowFn = time.Now
	}
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	return &videoRecoveryState{
		now:              nowFn,
		minPLIInterval:   cmp.Or(cfg.minPLIInterval, defaultMinPLIInterval),
		dropRecoverDelay: cmp.Or(cfg.dropRecoverDelay, defaultDropRecoverDelay),
		timer:            timer,
	}
}

func (r *videoRecoveryState) close() {
	r.cancelPending()
}

func (r *videoRecoveryState) timerCh() <-chan time.Time {
	if !r.pending {
		return nil
	}
	return r.timer.C
}

func (r *videoRecoveryState) noteKeyFrameSent() {
	r.lastKeyFrameAt = r.now()
	r.keyFrameArmed = false
	r.cancelPending()
}

func (r *videoRecoveryState) noteLosslessSent() {
	r.lastLosslessAt = r.now()
}

func (r *videoRecoveryState) requestPLI(idleLossless bool) recoveryDecision {
	now := r.now()
	ref := r.lastKeyFrameAt
	if idleLossless {
		ref = r.lastLosslessAt
	}
	if !ref.IsZero() && now.Sub(ref) < r.minPLIInterval {
		return recoverySuppressed
	}
	r.cancelPending()
	return recoveryNow
}

func (r *videoRecoveryState) noteDrop(hasKeyRequester bool) {
	if !hasKeyRequester {
		return
	}
	now := r.now()
	delay := r.dropRecoverDelay
	if !r.lastKeyFrameAt.IsZero() {
		if rem := r.minPLIInterval - now.Sub(r.lastKeyFrameAt); rem > delay {
			delay = rem
		}
	}
	r.schedule(now.Add(delay))
}

func (r *videoRecoveryState) onTimerFired() bool {
	if !r.pending {
		return false
	}
	r.pending = false
	r.pendingFireAt = time.Time{}
	return true
}

func (r *videoRecoveryState) armKeyFrameOnce(req media.KeyFrameRequester) {
	if req == nil || r.keyFrameArmed {
		return
	}
	req.RequestKeyFrame()
	r.keyFrameArmed = true
}

func (r *videoRecoveryState) forceKeyFrame(req media.KeyFrameRequester) {
	if req == nil {
		return
	}
	req.RequestKeyFrame()
	r.keyFrameArmed = true
}

func (r *videoRecoveryState) schedule(fireAt time.Time) {
	if r.pending && !fireAt.Before(r.pendingFireAt) {
		return
	}
	r.stopTimer()
	wait := max(time.Millisecond, fireAt.Sub(r.now()))
	r.timer.Reset(wait)
	r.pending = true
	r.pendingFireAt = fireAt
}

func (r *videoRecoveryState) cancelPending() {
	r.pending = false
	r.pendingFireAt = time.Time{}
	r.stopTimer()
}

func (r *videoRecoveryState) stopTimer() {
	if !r.timer.Stop() {
		select {
		case <-r.timer.C:
		default:
		}
	}
}

type drainedFrame struct {
	frame  chrome.CapturedFrame
	ok     bool
	closed bool
}

func drainLatestFrame(frames <-chan chrome.CapturedFrame) drainedFrame {
	var res drainedFrame
	for {
		select {
		case f, ok := <-frames:
			if !ok {
				res.closed = true
				return res
			}
			res.frame = f
			res.ok = true
		default:
			return res
		}
	}
}

func drainSignal(ch <-chan struct{}) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}
