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
	defaultMinPLIInterval     = 160 * time.Millisecond
	defaultDropRecoverDelay   = 120 * time.Millisecond
	defaultMaxPLIBackoff      = 2 * time.Second
	defaultRecoveryCalmWindow = 3 * time.Second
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
	maxPLIBackoff    time.Duration
	calmWindow       time.Duration
}

type videoRecoveryState struct {
	now              func() time.Time
	minPLIInterval   time.Duration
	dropRecoverDelay time.Duration
	maxPLIBackoff    time.Duration
	calmWindow       time.Duration

	lastKeyFrameAt      time.Time
	lastLosslessAt      time.Time
	lastMotionRestartAt time.Time
	consecutiveRestarts int
	keyFrameArmed       bool

	timer         *time.Timer
	pending       bool
	pendingFireAt time.Time
}

func newVideoRecoveryState(cfg recoveryConfig) *videoRecoveryState {
	nowFn := cfg.now
	if nowFn == nil {
		nowFn = time.Now
	}
	minPLI := cmp.Or(cfg.minPLIInterval, defaultMinPLIInterval)
	maxBackoff := max(cmp.Or(cfg.maxPLIBackoff, defaultMaxPLIBackoff), minPLI)
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	return &videoRecoveryState{
		now:              nowFn,
		minPLIInterval:   minPLI,
		dropRecoverDelay: cmp.Or(cfg.dropRecoverDelay, defaultDropRecoverDelay),
		maxPLIBackoff:    maxBackoff,
		calmWindow:       cmp.Or(cfg.calmWindow, defaultRecoveryCalmWindow),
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

func (r *videoRecoveryState) noteMotionRecovery() {
	now := r.now()
	if !r.lastMotionRestartAt.IsZero() && now.Sub(r.lastMotionRestartAt) < r.calmWindow {
		r.consecutiveRestarts++
	} else {
		r.consecutiveRestarts = 1
	}
	r.lastMotionRestartAt = now
}

func (r *videoRecoveryState) effectiveMotionCooldown(now time.Time) time.Duration {
	if !r.lastMotionRestartAt.IsZero() && now.Sub(r.lastMotionRestartAt) >= r.calmWindow {
		r.consecutiveRestarts = 0
	}
	if r.consecutiveRestarts <= 1 {
		return r.minPLIInterval
	}
	shift := min(r.consecutiveRestarts-1, 4)
	cooldown := r.minPLIInterval << shift
	return min(cooldown, r.maxPLIBackoff)
}

func (r *videoRecoveryState) requestPLI(idleLossless bool) recoveryDecision {
	now := r.now()
	if idleLossless {
		if !r.lastLosslessAt.IsZero() && now.Sub(r.lastLosslessAt) < r.minPLIInterval {
			return recoverySuppressed
		}
		r.cancelPending()
		return recoveryNow
	}
	cooldown := r.effectiveMotionCooldown(now)
	if !r.lastKeyFrameAt.IsZero() && now.Sub(r.lastKeyFrameAt) < cooldown {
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
	cooldown := r.effectiveMotionCooldown(now)
	if !r.lastKeyFrameAt.IsZero() {
		if rem := cooldown - now.Sub(r.lastKeyFrameAt); rem > delay {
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
