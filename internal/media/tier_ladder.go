package media

import (
	"cmp"
	"math"
	"sync"
	"time"
)

type AdaptiveTier string

const (
	TierLow      AdaptiveTier = "low"
	TierBalanced AdaptiveTier = "balanced"
	TierHigh     AdaptiveTier = "high"
	TierUltra    AdaptiveTier = "ultra"
)

const (
	defaultTierDownHold         = 1500 * time.Millisecond
	defaultTierUpHold           = 2500 * time.Millisecond
	defaultTierCooldown         = 2 * time.Second
	defaultTierHysteresisMargin = 0.15
	defaultTierEncodeBudgetMs   = 25.0
	defaultTierCPUHold          = 2 * time.Second
	defaultTierCPURecoverHold   = 15 * time.Second
	defaultIntraTierChangeRatio = 0.25

	tierBoundaryBalancedKbps = 1500
	tierBoundaryHighKbps     = 3800
	tierBoundaryUltraKbps    = 8800

	tierSevereCPUMultiplier = 1.5
	tierCPURecoverRatio     = 0.65
	tierMaxCPUBackoffShift  = 3
)

type EncoderProfile struct {
	Tier             AdaptiveTier
	BitrateKbps      int
	PreferFullChroma bool
	CRF              int
	VBVBufMultiplier float64
}

type EncoderProfileSetter interface {
	ApplyEncoderProfile(profile EncoderProfile)
}

type TierLadderConfig struct {
	Quality          QualityPreset
	Width            int
	Height           int
	DownHold         time.Duration
	UpHold           time.Duration
	Cooldown         time.Duration
	HysteresisMargin float64
	EncodeBudgetMs   float64
	CPUHold          time.Duration
	CPURecoverHold   time.Duration
	Now              func() time.Time
}

type TierInput struct {
	BWE      BWESnapshot
	Width    int
	Height   int
	EncodeMs float64
}

type tierSpec struct {
	tier         AdaptiveTier
	boundaryKbps int
	refKbps      int
	minKbps      int
	maxKbps      int
	crf          int
	vbvMult      float64
	fullChroma   bool
}

var tierSpecs = [...]tierSpec{
	{tier: TierLow, boundaryKbps: 0, refKbps: 1250, minKbps: 300, maxKbps: 2500, crf: 28, vbvMult: 1.5, fullChroma: false},
	{tier: TierBalanced, boundaryKbps: tierBoundaryBalancedKbps, refKbps: 2500, minKbps: 400, maxKbps: 6000, crf: 24, vbvMult: 2.5, fullChroma: false},
	{tier: TierHigh, boundaryKbps: tierBoundaryHighKbps, refKbps: 4000, minKbps: 800, maxKbps: 12000, crf: 18, vbvMult: 2.5, fullChroma: true},
	{tier: TierUltra, boundaryKbps: tierBoundaryUltraKbps, refKbps: 5500, minKbps: 1600, maxKbps: 20000, crf: 16, vbvMult: 3.0, fullChroma: true},
}

type holdTracker struct{ since time.Time }

func (h *holdTracker) elapsed(now time.Time, active bool, hold time.Duration) bool {
	if !active {
		h.since = time.Time{}
		return false
	}
	if h.since.IsZero() {
		h.since = now
		return false
	}
	return now.Sub(h.since) >= hold
}

type directionHold struct {
	active bool
	up     bool
	since  time.Time
}

func (d *directionHold) ready(now time.Time, up bool, hold time.Duration) bool {
	if !d.active || d.up != up {
		*d = directionHold{active: true, up: up, since: now}
		return false
	}
	return now.Sub(d.since) >= hold
}

type TierLadder struct {
	mu      sync.Mutex
	cfg     TierLadderConfig
	quality QualityPreset
	width   int
	height  int

	current          EncoderProfile
	coldStartPending bool
	fastSnapPending  bool
	lastChangeAt     time.Time

	tierHold directionHold
	brHold   directionHold

	cpuConstrained       bool
	severeCPUConstrained bool
	cpuTripCount         int
	cpuHighHold          holdTracker
	severeCPUHold        holdTracker
	cpuLowHold           holdTracker
}

func NewTierLadder(cfg TierLadderConfig) *TierLadder {
	norm := normalizeTierLadderConfig(cfg)
	l := &TierLadder{
		cfg:              norm,
		quality:          norm.Quality,
		width:            norm.Width,
		height:           norm.Height,
		coldStartPending: true,
		fastSnapPending:  true,
	}
	l.current = l.buildProfileLocked(initialTierForQuality(l.quality), BWESnapshot{})
	return l
}

func normalizeTierLadderConfig(cfg TierLadderConfig) TierLadderConfig {
	preset, err := ParseQualityPreset(string(cfg.Quality))
	if err != nil {
		preset = QualityBalanced
	}
	cfg.Quality = preset
	cfg.DownHold = cmp.Or(cfg.DownHold, defaultTierDownHold)
	cfg.UpHold = cmp.Or(cfg.UpHold, defaultTierUpHold)
	cfg.Cooldown = cmp.Or(cfg.Cooldown, defaultTierCooldown)
	if cfg.HysteresisMargin <= 0 || cfg.HysteresisMargin >= 0.5 {
		cfg.HysteresisMargin = defaultTierHysteresisMargin
	}
	if cfg.EncodeBudgetMs <= 0 {
		cfg.EncodeBudgetMs = defaultTierEncodeBudgetMs
	}
	cfg.CPUHold = cmp.Or(cfg.CPUHold, defaultTierCPUHold)
	cfg.CPURecoverHold = cmp.Or(cfg.CPURecoverHold, defaultTierCPURecoverHold)
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return cfg
}

func (l *TierLadder) Current() EncoderProfile {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.current
}

func (l *TierLadder) Quality() QualityPreset {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.quality
}

func (l *TierLadder) OnTransportUpgrade() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.coldStartPending, l.fastSnapPending = true, true
	l.resetPendingLocked()
}

func (l *TierLadder) SetQuality(preset QualityPreset, snap BWESnapshot) (EncoderProfile, bool) {
	parsed, err := ParseQualityPreset(string(preset))
	if err != nil {
		return l.Current(), false
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	l.quality = parsed
	l.resetPendingLocked()
	l.resetCPUStateLocked()

	targetTier := initialTierForQuality(parsed)
	l.coldStartPending = !snap.HasFeedback
	if snap.HasFeedback {
		targetTier = l.clampTierForPolicyLocked(coldStartTier(snap))
	}
	return l.commitProfileLocked(l.cfg.Now(), l.buildProfileLocked(targetTier, snap))
}

func (l *TierLadder) Evaluate(in TierInput) (EncoderProfile, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.cfg.Now()
	vpChanged := l.applyViewportDimsLocked(in.Width, in.Height)
	cpuChanged := l.updateCPUGuardrailLocked(now, in.EncodeMs)

	if l.coldStartPending && in.BWE.HasFeedback {
		l.coldStartPending = false
		tier := l.clampTierForPolicyLocked(coldStartTier(in.BWE))
		l.fastSnapPending = tierRank(tier) <= tierRank(TierBalanced)
		return l.snapToTierLocked(now, tier, in.BWE)
	}
	if l.fastSnapPending && in.BWE.HasFeedback && in.BWE.LinkState == LinkStateFast && in.BWE.EstimatedKbps >= l.enterThreshold(tierBoundaryUltraKbps) {
		l.fastSnapPending = false
		return l.snapToTierLocked(now, l.clampTierForPolicyLocked(coldStartTier(in.BWE)), in.BWE)
	}

	desired := l.selectDesiredTierLocked(in.BWE)
	if cpuChanged {
		return l.snapToTierLocked(now, desired, in.BWE)
	}
	if desired != l.current.Tier {
		if profile, changed := l.evaluateTierTransitionLocked(now, desired, in.BWE); changed {
			return profile, true
		}
		if vpChanged {
			return l.evaluateIntraTierLocked(now, in.BWE, true)
		}
		return l.current, false
	}

	l.tierHold = directionHold{}
	return l.evaluateIntraTierLocked(now, in.BWE, vpChanged)
}

func (l *TierLadder) applyViewportDimsLocked(width, height int) bool {
	if width <= 0 || height <= 0 || (width == l.width && height == l.height) {
		return false
	}
	l.width, l.height = width, height
	return true
}

func (l *TierLadder) snapToTierLocked(now time.Time, tier AdaptiveTier, snap BWESnapshot) (EncoderProfile, bool) {
	l.resetPendingLocked()
	return l.commitProfileLocked(now, l.buildProfileLocked(tier, snap))
}

func (l *TierLadder) commitProfileLocked(now time.Time, next EncoderProfile) (EncoderProfile, bool) {
	if next == l.current {
		return l.current, false
	}
	l.current = next
	l.lastChangeAt = now
	return l.current, true
}

func (l *TierLadder) evaluateTierTransitionLocked(now time.Time, desired AdaptiveTier, snap BWESnapshot) (EncoderProfile, bool) {
	l.brHold = directionHold{}
	up := tierRank(desired) > tierRank(l.current.Tier)
	if !l.tierHold.ready(now, up, l.holdForDirection(up)) || !l.cooldownElapsedLocked(now) {
		return l.current, false
	}
	return l.snapToTierLocked(now, desired, snap)
}

func (l *TierLadder) evaluateIntraTierLocked(now time.Time, snap BWESnapshot, vpChanged bool) (EncoderProfile, bool) {
	next := l.buildProfileLocked(l.current.Tier, snap)
	if next == l.current {
		l.brHold = directionHold{}
		return l.current, false
	}
	if vpChanged || next.PreferFullChroma != l.current.PreferFullChroma {
		l.brHold = directionHold{}
		return l.commitProfileLocked(now, next)
	}
	if !significantBitrateShift(l.current.BitrateKbps, next.BitrateKbps) {
		l.brHold = directionHold{}
		return l.current, false
	}
	up := next.BitrateKbps > l.current.BitrateKbps
	if !l.brHold.ready(now, up, l.holdForDirection(up)) || !l.cooldownElapsedLocked(now) {
		return l.current, false
	}
	l.brHold = directionHold{}
	return l.commitProfileLocked(now, next)
}

func (l *TierLadder) updateCPUGuardrailLocked(now time.Time, encodeMs float64) bool {
	if encodeMs <= 0 {
		return false
	}
	budget := l.effectiveEncodeBudgetMsLocked()
	changed := false
	if encodeMs > budget {
		l.cpuLowHold.since = time.Time{}
	}
	if !l.cpuConstrained && l.cpuHighHold.elapsed(now, encodeMs > budget, l.cfg.CPUHold) {
		l.cpuConstrained = true
		l.cpuTripCount++
		l.cpuHighHold = holdTracker{}
		changed = true
	}
	if !l.severeCPUConstrained && l.severeCPUHold.elapsed(now, encodeMs > budget*tierSevereCPUMultiplier, l.cfg.CPUHold) {
		l.severeCPUConstrained = true
		l.severeCPUHold = holdTracker{}
		changed = true
	}
	recovering := (l.cpuConstrained || l.severeCPUConstrained) && encodeMs <= budget*tierCPURecoverRatio
	if l.cpuLowHold.elapsed(now, recovering, l.effectiveCPURecoverHoldLocked()) {
		l.cpuConstrained, l.severeCPUConstrained = false, false
		l.cpuHighHold, l.severeCPUHold, l.cpuLowHold = holdTracker{}, holdTracker{}, holdTracker{}
		changed = true
	}
	return changed
}

func (l *TierLadder) effectiveEncodeBudgetMsLocked() float64 {
	budget := l.cfg.EncodeBudgetMs
	if pixels := l.width * l.height; pixels > 4_000_000 {
		budget *= min(float64(pixels)/4_000_000.0, 2.0)
	}
	return budget
}

func (l *TierLadder) effectiveCPURecoverHoldLocked() time.Duration {
	shift := min(max(l.cpuTripCount-1, 0), tierMaxCPUBackoffShift)
	return l.cfg.CPURecoverHold << shift
}

func (l *TierLadder) selectDesiredTierLocked(snap BWESnapshot) AdaptiveTier {
	if snap.EstimatedKbps <= 0 {
		return l.clampTierForPolicyLocked(l.current.Tier)
	}
	if snap.LinkState == LinkStateCongested {
		if snap.EstimatedKbps < l.dropThreshold(tierBoundaryBalancedKbps) {
			return l.clampTierForPolicyLocked(TierLow)
		}
		if snap.EstimatedKbps < l.dropThreshold(tierBoundaryHighKbps) {
			return l.clampTierForPolicyLocked(TierBalanced)
		}
		return l.clampTierForPolicyLocked(TierHigh)
	}

	rank := tierRank(l.current.Tier)
	for rank > 0 && snap.EstimatedKbps < l.dropThreshold(tierSpecs[rank].boundaryKbps) {
		rank--
	}
	for rank < len(tierSpecs)-1 && l.canClimbToRankLocked(rank+1, snap) {
		rank++
	}
	return l.clampTierForPolicyLocked(tierSpecs[rank].tier)
}

func (l *TierLadder) canClimbToRankLocked(targetRank int, snap BWESnapshot) bool {
	if snap.Overusing {
		return false
	}
	spec := tierSpecs[targetRank]
	if spec.tier == TierUltra && (!snap.HasFeedback || snap.LinkState != LinkStateFast) {
		return false
	}
	return snap.EstimatedKbps >= l.enterThreshold(spec.boundaryKbps)
}

func (l *TierLadder) clampTierForPolicyLocked(tier AdaptiveTier) AdaptiveTier {
	maxTier := maxTierForQuality(l.quality)
	if l.quality == QualityAuto && l.cpuConstrained && tierRank(maxTier) > tierRank(TierBalanced) {
		maxTier = TierBalanced
	}
	if tierRank(tier) > tierRank(maxTier) {
		return maxTier
	}
	return tier
}

func (l *TierLadder) buildProfileLocked(tier AdaptiveTier, snap BWESnapshot) EncoderProfile {
	spec := tierSpecs[tierRank(tier)]
	vpKbps := viewportBitrateInBounds(l.width, l.height, qualityProfile{
		refKbps: spec.refKbps,
		minKbps: spec.minKbps,
		maxKbps: spec.maxKbps,
	})
	bitrate := vpKbps
	if (snap.HasFeedback || snap.LinkState == LinkStateCongested || snap.Overusing) && snap.EstimatedKbps > 0 {
		factor := 0.85
		if tier == TierUltra {
			factor = 0.90
		}
		budget := int(math.Round(float64(snap.EstimatedKbps) * factor))
		capped := quantizeBitrateKbps(min(vpKbps, budget))
		bitrate = clampInt(min(capped, snap.EstimatedKbps), spec.minKbps, spec.maxKbps)
	}
	return EncoderProfile{
		Tier:             tier,
		BitrateKbps:      bitrate,
		PreferFullChroma: l.preferFullChromaLocked(spec),
		CRF:              spec.crf,
		VBVBufMultiplier: spec.vbvMult,
	}
}

func (l *TierLadder) preferFullChromaLocked(spec tierSpec) bool {
	switch l.quality {
	case QualityLow, QualityBalanced:
		return false
	case QualityHigh:
		return !l.severeCPUConstrained
	default:
		return spec.fullChroma && !l.cpuConstrained
	}
}

func (l *TierLadder) holdForDirection(up bool) time.Duration {
	if up {
		return l.cfg.UpHold
	}
	return l.cfg.DownHold
}
func (l *TierLadder) enterThreshold(base int) int {
	return int(math.Round(float64(base) * (1.0 + l.cfg.HysteresisMargin)))
}
func (l *TierLadder) dropThreshold(base int) int {
	return int(math.Round(float64(base) * (1.0 - l.cfg.HysteresisMargin)))
}
func (l *TierLadder) cooldownElapsedLocked(now time.Time) bool {
	return l.lastChangeAt.IsZero() || now.Sub(l.lastChangeAt) >= l.cfg.Cooldown
}
func (l *TierLadder) resetPendingLocked() { l.tierHold, l.brHold = directionHold{}, directionHold{} }

func (l *TierLadder) resetCPUStateLocked() {
	l.cpuConstrained, l.severeCPUConstrained, l.cpuTripCount = false, false, 0
	l.cpuHighHold, l.severeCPUHold, l.cpuLowHold = holdTracker{}, holdTracker{}, holdTracker{}
}
func coldStartTier(snap BWESnapshot) AdaptiveTier {
	if snap.LinkState == LinkStateCongested {
		if snap.EstimatedKbps < tierBoundaryBalancedKbps {
			return TierLow
		}
		return TierBalanced
	}
	for i := len(tierSpecs) - 1; i > 0; i-- {
		spec := tierSpecs[i]
		if spec.tier == TierUltra && snap.LinkState != LinkStateFast {
			continue
		}
		if snap.EstimatedKbps >= spec.boundaryKbps {
			return spec.tier
		}
	}
	return TierLow
}
func initialTierForQuality(quality QualityPreset) AdaptiveTier {
	switch quality {
	case QualityLow:
		return TierLow
	case QualityHigh:
		return TierHigh
	default:
		return TierBalanced
	}
}
func maxTierForQuality(quality QualityPreset) AdaptiveTier {
	switch quality {
	case QualityLow:
		return TierLow
	case QualityBalanced:
		return TierBalanced
	default:
		return TierUltra
	}
}
func tierRank(tier AdaptiveTier) int {
	for i, s := range tierSpecs {
		if s.tier == tier {
			return i
		}
	}
	return 1
}

func quantizeBitrateKbps(kbps int) int {
	step := 50.0
	if kbps >= 4000 {
		step = 500.0
	} else if kbps >= 1000 {
		step = 200.0
	}
	return int(math.Round(float64(kbps)/step)) * int(step)
}
func significantBitrateShift(cur, next int) bool {
	if cur <= 0 {
		return next > 0
	}
	return math.Abs(float64(next-cur))/float64(cur) >= defaultIntraTierChangeRatio
}
