package media

import (
	"cmp"
	"math"
	"time"
)

const (
	DefaultMinBitrateKbps    = 400
	DefaultMaxBitrateKbps    = 6000
	defaultStepDownFactor    = 0.75
	defaultStepUpFactor      = 1.15
	defaultMinChangeRatio    = 0.10
	defaultCongestionSamples = 3
	defaultRecoverySamples   = 8
	defaultStepDownCooldown  = 1500 * time.Millisecond
	defaultStepUpCooldown    = 4 * time.Second
	defaultSlowSendThreshold = 60 * time.Millisecond
	minBitrateStepKbps       = 50
	referenceViewportPixels  = 1280.0 * 720.0
)

type BitrateSetter interface {
	SetBitrate(kbps int)
}

type BitrateConfig struct {
	MinKbps           int
	MaxKbps           int
	StepDownFactor    float64
	StepUpFactor      float64
	MinChangeRatio    float64
	CongestionSamples int
	RecoverySamples   int
	StepDownCooldown  time.Duration
	StepUpCooldown    time.Duration
	SlowSendThreshold time.Duration
	Now               func() time.Time
}

type SendObservation struct {
	Width         int
	Height        int
	SendDuration  time.Duration
	QueuedFrames  int
	QueueCapacity int
	DroppedFrames uint64
}

type bitrateBounds struct {
	minKbps int
	maxKbps int
}

func ViewportBaseBitrateKbps(width, height int) int {
	return viewportBitrateInBounds(width, height, bitrateBounds{
		minKbps: DefaultMinBitrateKbps,
		maxKbps: DefaultMaxBitrateKbps,
	})
}

func viewportBitrateInBounds(width, height int, bounds bitrateBounds) int {
	if width <= 0 || height <= 0 {
		return clampInt(defaultBitrateKbps, bounds.minKbps, bounds.maxKbps)
	}
	pixels := float64(width) * float64(height)
	raw := int(math.Round(pixels * float64(defaultBitrateKbps) / referenceViewportPixels))
	return clampInt(raw, bounds.minKbps, bounds.maxKbps)
}

type BitrateController struct {
	cfg             BitrateConfig
	width           int
	height          int
	baseKbps        int
	currentKbps     int
	scale           float64
	congestedStreak int
	healthyStreak   int
	lastChangeAt    time.Time
}

func NewBitrateController(cfg BitrateConfig, width, height int) *BitrateController {
	cfg = normalizeBitrateConfig(cfg)
	base := viewportBitrateInBounds(width, height, bitrateBounds{minKbps: cfg.MinKbps, maxKbps: cfg.MaxKbps})
	return &BitrateController{
		cfg:         cfg,
		width:       width,
		height:      height,
		baseKbps:    base,
		currentKbps: base,
		scale:       1.0,
	}
}

func (c *BitrateController) TargetKbps() int {
	return c.currentKbps
}

func (c *BitrateController) Observe(obs SendObservation) (int, bool) {
	now := c.cfg.Now()
	if target, changed := c.applyViewportChange(obs, now); changed {
		c.updateStreaks(obs)
		return target, true
	}

	congested, healthy := c.classifyObservation(obs)
	if congested {
		c.congestedStreak++
		c.healthyStreak = 0
		return c.tryStepDown(now)
	}
	if healthy {
		c.healthyStreak++
		c.congestedStreak = 0
		return c.tryStepUp(now)
	}
	c.congestedStreak = 0
	c.healthyStreak = 0
	return c.currentKbps, false
}

func (c *BitrateController) applyViewportChange(obs SendObservation, now time.Time) (int, bool) {
	if obs.Width <= 0 || obs.Height <= 0 {
		return c.currentKbps, false
	}
	if obs.Width == c.width && obs.Height == c.height {
		return c.currentKbps, false
	}

	c.width = obs.Width
	c.height = obs.Height
	c.baseKbps = viewportBitrateInBounds(obs.Width, obs.Height, bitrateBounds{minKbps: c.cfg.MinKbps, maxKbps: c.cfg.MaxKbps})
	desired := clampInt(int(math.Round(float64(c.baseKbps)*c.scale)), c.cfg.MinKbps, c.cfg.MaxKbps)
	if desired == c.currentKbps {
		return c.currentKbps, false
	}
	c.currentKbps = desired
	c.lastChangeAt = now
	return c.currentKbps, true
}

func (c *BitrateController) updateStreaks(obs SendObservation) {
	congested, healthy := c.classifyObservation(obs)
	if congested {
		c.congestedStreak++
		c.healthyStreak = 0
		return
	}
	if healthy {
		c.healthyStreak++
		c.congestedStreak = 0
		return
	}
	c.congestedStreak = 0
	c.healthyStreak = 0
}

func (c *BitrateController) classifyObservation(obs SendObservation) (congested, healthy bool) {
	if obs.DroppedFrames > 0 || obs.SendDuration >= c.cfg.SlowSendThreshold {
		return true, false
	}
	if obs.QueueCapacity > 0 {
		highWater := max(1, (obs.QueueCapacity*3+3)/4)
		if obs.QueuedFrames >= highWater {
			return true, false
		}
		if obs.QueuedFrames > obs.QueueCapacity/4 {
			return false, false
		}
	}
	if obs.SendDuration >= c.cfg.SlowSendThreshold/2 {
		return false, false
	}
	return false, true
}

func (c *BitrateController) tryStepDown(now time.Time) (int, bool) {
	if c.congestedStreak < c.cfg.CongestionSamples || !c.cooldownElapsed(now, c.cfg.StepDownCooldown) {
		return c.currentKbps, false
	}
	if c.currentKbps <= c.cfg.MinKbps {
		c.congestedStreak = 0
		return c.currentKbps, false
	}

	desired := max(c.cfg.MinKbps, int(math.Round(float64(c.currentKbps)*c.cfg.StepDownFactor)))
	if desired >= c.currentKbps {
		desired = max(c.cfg.MinKbps, c.currentKbps-minBitrateStepKbps)
	}
	if desired != c.cfg.MinKbps && !c.isSignificantChange(desired) {
		return c.currentKbps, false
	}

	c.currentKbps = desired
	c.scale = min(1.0, float64(desired)/float64(c.baseKbps))
	c.lastChangeAt = now
	c.congestedStreak = 0
	return c.currentKbps, true
}

func (c *BitrateController) tryStepUp(now time.Time) (int, bool) {
	if c.currentKbps >= c.baseKbps {
		c.scale = 1.0
		c.healthyStreak = 0
		return c.currentKbps, false
	}
	if c.healthyStreak < c.cfg.RecoverySamples || !c.cooldownElapsed(now, c.cfg.StepUpCooldown) {
		return c.currentKbps, false
	}

	scaled := int(math.Round(float64(c.currentKbps) * c.cfg.StepUpFactor))
	desired := min(c.baseKbps, max(c.currentKbps+minBitrateStepKbps, scaled))
	if desired != c.baseKbps && !c.isSignificantChange(desired) {
		return c.currentKbps, false
	}

	c.currentKbps = desired
	c.scale = min(1.0, float64(desired)/float64(c.baseKbps))
	c.lastChangeAt = now
	c.healthyStreak = 0
	return c.currentKbps, true
}

func (c *BitrateController) cooldownElapsed(now time.Time, cooldown time.Duration) bool {
	if c.lastChangeAt.IsZero() {
		return true
	}
	return now.Sub(c.lastChangeAt) >= cooldown
}

func (c *BitrateController) isSignificantChange(desired int) bool {
	delta := desired - c.currentKbps
	if delta < 0 {
		delta = -delta
	}
	minDelta := max(minBitrateStepKbps, int(math.Round(float64(c.currentKbps)*c.cfg.MinChangeRatio)))
	return delta >= minDelta
}

func normalizeBitrateConfig(cfg BitrateConfig) BitrateConfig {
	cfg.MinKbps = cmp.Or(cfg.MinKbps, DefaultMinBitrateKbps)
	cfg.MaxKbps = cmp.Or(cfg.MaxKbps, DefaultMaxBitrateKbps)
	if cfg.MaxKbps < cfg.MinKbps {
		cfg.MaxKbps = cfg.MinKbps
	}
	if cfg.StepDownFactor <= 0 || cfg.StepDownFactor >= 1 {
		cfg.StepDownFactor = defaultStepDownFactor
	}
	if cfg.StepUpFactor <= 1 {
		cfg.StepUpFactor = defaultStepUpFactor
	}
	if cfg.MinChangeRatio <= 0 || cfg.MinChangeRatio >= 1 {
		cfg.MinChangeRatio = defaultMinChangeRatio
	}
	cfg.CongestionSamples = cmp.Or(cfg.CongestionSamples, defaultCongestionSamples)
	cfg.RecoverySamples = cmp.Or(cfg.RecoverySamples, defaultRecoverySamples)
	cfg.StepDownCooldown = cmp.Or(cfg.StepDownCooldown, defaultStepDownCooldown)
	cfg.StepUpCooldown = cmp.Or(cfg.StepUpCooldown, defaultStepUpCooldown)
	cfg.SlowSendThreshold = cmp.Or(cfg.SlowSendThreshold, defaultSlowSendThreshold)
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return cfg
}

func clampInt(v, lo, hi int) int {
	return min(max(v, lo), hi)
}
