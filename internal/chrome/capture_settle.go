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
	isDownscaled := exp.phys.width > exp.css.width && frame.Width < exp.phys.width-viewportMatchTolerancePx
	if !isDownscaled {
		r.clearSettled()
		if r.opts.IdleLossless {
			r.sendSettleTarget(settleTarget{
				sessionID:   ref.sessionID,
				gen:         ref.gen,
				seq:         ref.seq,
				prevWidth:   frame.Width,
				delay:       r.opts.IdleLosslessDelay,
				losslessPNG: true,
			})
			return true
		}
		r.sendSettleTarget(settleTarget{})
		return true
	}

	if r.holdIfSettled(ref, frame) {
		return false
	}

	delay := r.opts.HiDPISettleDelay
	if r.opts.IdleLossless {
		delay = r.opts.IdleLosslessDelay
	}
	r.sendSettleTarget(settleTarget{
		sessionID:      ref.sessionID,
		gen:            ref.gen,
		seq:            ref.seq,
		prevWidth:      frame.Width,
		delay:          delay,
		losslessPNG:    r.opts.IdleLossless,
		requireUpscale: !r.opts.IdleLossless,
		trackSettled:   true,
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
