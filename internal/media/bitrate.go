package media

import (
	"cmp"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"
)

const (
	DefaultMinBitrateKbps     = 400
	DefaultMaxBitrateKbps     = 6000
	defaultStepDownFactor     = 0.75
	defaultStepUpFactor       = 1.25
	defaultMinChangeRatio     = 0.20
	defaultCongestionSamples  = 5
	defaultRecoverySamples    = 15
	defaultStepDownCooldown   = 3 * time.Second
	defaultStepUpCooldown     = 8 * time.Second
	defaultSlowSendThreshold  = 100 * time.Millisecond
	defaultRestartGracePeriod = 1 * time.Second
	maxStepUpBackoff          = 2
	minBitrateStepKbps        = 50
	referenceViewportPixels   = 1280.0 * 720.0
)

type BitrateSetter interface {
	SetBitrate(kbps int)
}

type QualityPreset string

const (
	QualityAuto     QualityPreset = "auto"
	QualityLow      QualityPreset = "low"
	QualityBalanced QualityPreset = "balanced"
	QualityHigh     QualityPreset = "high"
)

type qualityProfile struct {
	refKbps int
	minKbps int
	maxKbps int
}

func ParseQualityPreset(raw string) (QualityPreset, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(QualityBalanced):
		return QualityBalanced, nil
	case string(QualityAuto):
		return QualityAuto, nil
	case string(QualityLow):
		return QualityLow, nil
	case string(QualityHigh):
		return QualityHigh, nil
	default:
		return "", fmt.Errorf("media: unsupported quality preset %q", raw)
	}
}

func profileForQuality(quality QualityPreset) qualityProfile {
	switch quality {
	case QualityAuto:
		return qualityProfile{refKbps: 4000, minKbps: 800, maxKbps: 12000}
	case QualityLow:
		return qualityProfile{refKbps: 1250, minKbps: 300, maxKbps: 2500}
	case QualityHigh:
		return qualityProfile{refKbps: 4000, minKbps: 800, maxKbps: 10000}
	default:
		return qualityProfile{refKbps: defaultBitrateKbps, minKbps: DefaultMinBitrateKbps, maxKbps: DefaultMaxBitrateKbps}
	}
}

type BitrateConfig struct {
	Quality            QualityPreset
	MinKbps            int
	MaxKbps            int
	StepDownFactor     float64
	StepUpFactor       float64
	MinChangeRatio     float64
	CongestionSamples  int
	RecoverySamples    int
	StepDownCooldown   time.Duration
	StepUpCooldown     time.Duration
	SlowSendThreshold  time.Duration
	RestartGracePeriod time.Duration
	Now                func() time.Time
}

type SendObservation struct {
	Width            int
	Height           int
	SendDuration     time.Duration
	QueuedFrames     int
	QueueCapacity    int
	DroppedFrames    uint64
	EncoderRestarted bool
}

func ViewportBaseBitrateKbps(width, height int) int {
	return ViewportBaseBitrateKbpsForQuality(width, height, QualityBalanced)
}

func ViewportBaseBitrateKbpsForQuality(width, height int, quality QualityPreset) int {
	preset, err := ParseQualityPreset(string(quality))
	if err != nil {
		preset = QualityBalanced
	}
	return viewportBitrateInBounds(width, height, profileForQuality(preset))
}

func viewportBitrateInBounds(width, height int, bounds qualityProfile) int {
	ref := cmp.Or(bounds.refKbps, defaultBitrateKbps)
	if width <= 0 || height <= 0 {
		return clampInt(ref, bounds.minKbps, bounds.maxKbps)
	}
	pixels := float64(width) * float64(height)
	raw := int(math.Round(pixels * float64(ref) / referenceViewportPixels))
	return clampInt(raw, bounds.minKbps, bounds.maxKbps)
}

type BitrateController struct {
	mu                sync.Mutex
	cfg               BitrateConfig
	quality           QualityPreset
	refKbps           int
	width             int
	height            int
	baseKbps          int
	currentKbps       int
	scale             float64
	congestedStreak   int
	healthyStreak     int
	lastChangeAt      time.Time
	lastStepUpAt      time.Time
	restartGraceUntil time.Time
	stepUpBackoff     int
}

func NewBitrateController(cfg BitrateConfig, width, height int) *BitrateController {
	norm := normalizeBitrateConfig(cfg)
	base := viewportBitrateInBounds(width, height, qualityProfile{
		refKbps: norm.profile.refKbps,
		minKbps: norm.cfg.MinKbps,
		maxKbps: norm.cfg.MaxKbps,
	})
	return &BitrateController{
		cfg:         norm.cfg,
		quality:     norm.preset,
		refKbps:     norm.profile.refKbps,
		width:       width,
		height:      height,
		baseKbps:    base,
		currentKbps: base,
		scale:       1.0,
	}
}

func (c *BitrateController) TargetKbps() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.currentKbps
}

func (c *BitrateController) Quality() QualityPreset {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.quality
}

func (c *BitrateController) SetQuality(preset QualityPreset) (int, bool) {
	parsed, err := ParseQualityPreset(string(preset))
	if err != nil {
		return c.TargetKbps(), false
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	profile := profileForQuality(parsed)
	c.quality = parsed
	c.refKbps = profile.refKbps
	c.cfg.Quality = parsed
	c.cfg.MinKbps = profile.minKbps
	c.cfg.MaxKbps = profile.maxKbps
	c.baseKbps = viewportBitrateInBounds(c.width, c.height, qualityProfile{
		refKbps: c.refKbps,
		minKbps: c.cfg.MinKbps,
		maxKbps: c.cfg.MaxKbps,
	})
	c.scale = 1.0
	c.congestedStreak = 0
	c.healthyStreak = 0
	c.stepUpBackoff = 0
	c.lastStepUpAt = time.Time{}
	if c.currentKbps == c.baseKbps {
		return c.currentKbps, false
	}
	now := c.cfg.Now()
	c.currentKbps = c.baseKbps
	c.lastChangeAt = now
	c.armRestartGrace(now)
	return c.currentKbps, true
}

func (c *BitrateController) UpdateViewport(width, height int) (int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.applyViewportChange(width, height, c.cfg.Now())
}

func (c *BitrateController) Observe(obs SendObservation) (int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.cfg.Now()
	target, vpChanged := c.applyViewportChange(obs.Width, obs.Height, now)
	if obs.EncoderRestarted {
		c.armRestartGrace(now)
		c.congestedStreak = 0
		return target, vpChanged
	}
	if vpChanged {
		return target, true
	}
	if c.inRestartGrace(now) {
		c.congestedStreak = 0
		return c.currentKbps, false
	}
	congested, healthy := c.updateStreaks(obs)
	if congested {
		return c.tryStepDown(now)
	}
	if healthy {
		return c.tryStepUp(now)
	}
	return c.currentKbps, false
}

func (c *BitrateController) applyViewportChange(width, height int, now time.Time) (int, bool) {
	if width <= 0 || height <= 0 {
		return c.currentKbps, false
	}
	if width == c.width && height == c.height {
		return c.currentKbps, false
	}

	c.width = width
	c.height = height
	c.congestedStreak = 0
	c.armRestartGrace(now)
	c.baseKbps = viewportBitrateInBounds(width, height, qualityProfile{
		refKbps: c.refKbps,
		minKbps: c.cfg.MinKbps,
		maxKbps: c.cfg.MaxKbps,
	})
	desired := clampInt(int(math.Round(float64(c.baseKbps)*c.scale)), c.cfg.MinKbps, c.cfg.MaxKbps)
	if desired == c.currentKbps {
		return c.currentKbps, false
	}
	c.currentKbps = desired
	c.lastChangeAt = now
	return c.currentKbps, true
}

func (c *BitrateController) updateStreaks(obs SendObservation) (congested, healthy bool) {
	congested, healthy = c.classifyObservation(obs)
	if congested {
		c.congestedStreak++
		c.healthyStreak = 0
		return true, false
	}
	if healthy {
		c.healthyStreak++
		c.congestedStreak = 0
		return false, true
	}
	c.congestedStreak = 0
	c.healthyStreak = 0
	return false, false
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

	if !c.lastStepUpAt.IsZero() && now.Sub(c.lastStepUpAt) < 2*c.effectiveStepUpCooldown() {
		c.stepUpBackoff = min(c.stepUpBackoff+1, maxStepUpBackoff)
	}
	c.currentKbps = desired
	c.scale = min(1.0, float64(desired)/float64(c.baseKbps))
	c.lastChangeAt = now
	c.armRestartGrace(now)
	c.congestedStreak = 0
	return c.currentKbps, true
}

func (c *BitrateController) tryStepUp(now time.Time) (int, bool) {
	if c.currentKbps >= c.baseKbps {
		c.scale = 1.0
		c.healthyStreak = 0
		c.stepUpBackoff = 0
		return c.currentKbps, false
	}
	if c.healthyStreak < c.cfg.RecoverySamples || !c.cooldownElapsed(now, c.effectiveStepUpCooldown()) {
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
	c.lastStepUpAt = now
	c.armRestartGrace(now)
	c.healthyStreak = 0
	if c.currentKbps >= c.baseKbps {
		c.stepUpBackoff = 0
	}
	return c.currentKbps, true
}

func (c *BitrateController) effectiveStepUpCooldown() time.Duration {
	return c.cfg.StepUpCooldown << c.stepUpBackoff
}

func (c *BitrateController) armRestartGrace(now time.Time) {
	if c.cfg.RestartGracePeriod <= 0 {
		return
	}
	until := now.Add(c.cfg.RestartGracePeriod)
	if until.After(c.restartGraceUntil) {
		c.restartGraceUntil = until
	}
}

func (c *BitrateController) inRestartGrace(now time.Time) bool {
	return !c.restartGraceUntil.IsZero() && now.Before(c.restartGraceUntil)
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

type normalizedBitrate struct {
	cfg     BitrateConfig
	preset  QualityPreset
	profile qualityProfile
}

func normalizeBitrateConfig(cfg BitrateConfig) normalizedBitrate {
	preset, err := ParseQualityPreset(string(cfg.Quality))
	if err != nil {
		preset = QualityBalanced
	}
	profile := profileForQuality(preset)
	cfg.Quality = preset
	cfg.MinKbps = cmp.Or(cfg.MinKbps, profile.minKbps)
	cfg.MaxKbps = cmp.Or(cfg.MaxKbps, profile.maxKbps)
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
	if cfg.RestartGracePeriod == 0 {
		cfg.RestartGracePeriod = defaultRestartGracePeriod
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return normalizedBitrate{cfg: cfg, preset: preset, profile: profile}
}

func clampInt(v, lo, hi int) int {
	return min(max(v, lo), hi)
}
