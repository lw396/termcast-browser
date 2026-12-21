package chrome

import (
	"context"
	"math"
	"sync"
	"time"
)

const (
	minMotionScale     = 0.5
	fullMotionScale    = 1.0
	motionScaleEpsilon = 0.001
)

type CapturePacing struct {
	MinFrameInterval   time.Duration
	AllowInteractBoost bool
	MotionScale        float64
}

type capturePacingState struct {
	mu                 sync.Mutex
	active             bool
	minFrameInterval   time.Duration
	allowInteractBoost bool
	motionScale        float64
	prevMotionScale    float64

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
		if base <= 0 {
			return base
		}
		if c.inInteractionBoost(now) {
			return min(base, defaultInteractiveFrameInterval)
		}
		return base
	}

	effective := base
	if dynInterval > 0 {
		effective = dynInterval
	}
	if effective <= 0 {
		return effective
	}
	if allowBoost && c.inInteractionBoost(now) {
		return min(effective, defaultInteractiveFrameInterval)
	}
	return effective
}

func (c *Client) matchesMotionBounds(exp expectedViewport, got pageMetrics) bool {
	if dimsNear(got, exp.phys) || dimsNear(got, exp.css) {
		return true
	}
	curScale, prevScale := c.currentMotionScales()
	if cur := scaledScreencastBounds(exp, curScale); cur.width > 0 && dimsNear(got, cur) {
		return true
	}
	if prev := scaledScreencastBounds(exp, prevScale); prev.width > 0 && dimsNear(got, prev) {
		return true
	}
	return false
}

func (r *captureRunner) applyMotionScale(ctx context.Context) {
	curSession, _ := r.currentSession()
	exp := r.client.expectedUserViewport(curSession)
	if exp.phys.width <= 0 || exp.phys.height <= 0 {
		return
	}
	r.client.stopScreencastBestEffort(curSession)
	startCtx, cancel := context.WithTimeout(ctx, cdpOpTimeout)
	defer cancel()
	_ = r.client.startScreencastCommand(startCtx, curSession, r.currentFormat())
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
