package media

import (
	"cmp"
	"math"
	"sync"
	"time"
)

type LinkState string

const (
	LinkStateFast      LinkState = "fast"
	LinkStateNormal    LinkState = "normal"
	LinkStateCongested LinkState = "congested"
)

const (
	defaultBWEMinKbps        = 300
	defaultBWEMaxKbps        = 20000
	bweMinViewportFloorKbps  = 200
	bweMinViewportCeilKbps   = 800
	bweMaxViewportFloorKbps  = 4500
	bweRefViewportMaxKbps    = 14000
	defaultBWEInitialKbps    = 6000
	bweColdStartFastKbps     = 16000
	bweColdStartNormalKbps   = 3600
	bweColdStartSlowKbps     = 1500
	defaultBWEFastRTT        = 25 * time.Millisecond
	defaultBWESlowRTT        = 80 * time.Millisecond
	bweFastPromoteMaxSamples = 5
	defaultBWEMinRTTWindow   = 10 * time.Second
	bweFastMinKbps           = 8000
	bweCongestedMaxKbps      = 1200
	bweRecentDropHold        = 2 * time.Second
	bweRecentOveruseHold     = 1 * time.Second
	bweLossRecoveryHold      = 500 * time.Millisecond
	bweQueueCongestHold      = 1500 * time.Millisecond
	bweMinRateUpdateInterval = 50 * time.Millisecond
	bweMaxRateUpdateInterval = 1 * time.Second
	bweDefaultOveruseThresh  = 10.0
	bweMinOveruseThresh      = 6.0
	bweMaxOveruseThresh      = 25.0
	bweBacklogThreshold      = 3
	bweRTTAlpha              = 0.25
	bweThroughputAlpha       = 0.35
	bweDelayTrendAlpha       = 0.35
)

type BWEConfig struct {
	MinKbps          int
	MaxKbps          int
	Width            int
	Height           int
	FastRTTThreshold time.Duration
	SlowRTTThreshold time.Duration
	MinRTTWindow     time.Duration
	Now              func() time.Time
}

func ViewportBWEBounds(width, height int) (int, int) {
	if width <= 0 || height <= 0 {
		return defaultBWEMinKbps, defaultBWEMaxKbps
	}
	scale := math.Sqrt(float64(width) * float64(height) / referenceViewportPixels)
	minKbps := clampInt(int(math.Round(float64(defaultBWEMinKbps)*scale)), bweMinViewportFloorKbps, bweMinViewportCeilKbps)
	maxKbps := clampInt(int(math.Round(float64(bweRefViewportMaxKbps)*scale)), bweMaxViewportFloorKbps, defaultBWEMaxKbps)
	return minKbps, maxKbps
}

type NetworkFeedbackObservation struct {
	RTT             time.Duration
	BytesReceived   uint64
	FramesReceived  uint32
	Window          time.Duration
	QueueDelayDelta time.Duration
	RenderBacklog   int
	FramesDropped   uint32
}

type BWESnapshot struct {
	EstimatedKbps       int
	RTTMs               float64
	MinRTTMs            float64
	LinkState           LinkState
	Overusing           bool
	HasFeedback         bool
	DelayTargetKbps     int
	LossTargetKbps      int
	AckedThroughputKbps int
}

type rttSample struct {
	at  time.Time
	rtt time.Duration
}

type BandwidthEstimator struct {
	mu        sync.Mutex
	cfg       BWEConfig
	viewportW int
	viewportH int

	hasFeedback      bool
	coldStartPending bool
	fastPromoteLeft  int

	delayTargetKbps int
	lossTargetKbps  int
	ackedKbps       float64

	hasRTT          bool
	smoothedRTT     time.Duration
	minRTT          time.Duration
	rttWindow       []rttSample
	delayTrendMs    float64
	overuseThreshMs float64
	overuseStreak   int
	overusing       bool
	queueCongested  bool
	sendCongestCnt  int

	lastFeedbackAt       time.Time
	lastSendAt           time.Time
	lastDropAt           time.Time
	lastOveruseAt        time.Time
	lastQueueCongestedAt time.Time
}

func NewBandwidthEstimator(cfg BWEConfig) *BandwidthEstimator {
	norm := normalizeBWEConfig(cfg)
	initKbps := clampInt(defaultBWEInitialKbps, norm.MinKbps, norm.MaxKbps)
	return &BandwidthEstimator{
		cfg:              norm,
		viewportW:        norm.Width,
		viewportH:        norm.Height,
		coldStartPending: true,
		fastPromoteLeft:  bweFastPromoteMaxSamples,
		delayTargetKbps:  initKbps,
		lossTargetKbps:   initKbps,
		overuseThreshMs:  bweDefaultOveruseThresh,
	}
}

func (e *BandwidthEstimator) SetViewport(width, height int) {
	if width <= 0 || height <= 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if width == e.viewportW && height == e.viewportH {
		return
	}
	e.viewportW = width
	e.viewportH = height
	e.cfg.MinKbps, e.cfg.MaxKbps = ViewportBWEBounds(width, height)
	e.delayTargetKbps = clampInt(e.delayTargetKbps, e.cfg.MinKbps, e.cfg.MaxKbps)
	e.lossTargetKbps = clampInt(e.lossTargetKbps, e.cfg.MinKbps, e.cfg.MaxKbps)
}

func normalizeBWEConfig(cfg BWEConfig) BWEConfig {
	defMin, defMax := ViewportBWEBounds(cfg.Width, cfg.Height)
	cfg.MinKbps = cmp.Or(cfg.MinKbps, defMin)
	cfg.MaxKbps = cmp.Or(cfg.MaxKbps, defMax)
	if cfg.MaxKbps < cfg.MinKbps {
		cfg.MaxKbps = cfg.MinKbps
	}
	cfg.FastRTTThreshold = cmp.Or(cfg.FastRTTThreshold, defaultBWEFastRTT)
	cfg.SlowRTTThreshold = cmp.Or(cfg.SlowRTTThreshold, defaultBWESlowRTT)
	if cfg.SlowRTTThreshold < cfg.FastRTTThreshold {
		cfg.SlowRTTThreshold = cfg.FastRTTThreshold
	}
	cfg.MinRTTWindow = cmp.Or(cfg.MinRTTWindow, defaultBWEMinRTTWindow)
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return cfg
}

func (e *BandwidthEstimator) ObserveFeedback(obs NetworkFeedbackObservation) BWESnapshot {
	e.mu.Lock()
	defer e.mu.Unlock()

	now := e.cfg.Now()
	e.hasFeedback = true

	var sampleKbps float64
	if obs.Window > 0 && obs.BytesReceived > 0 {
		sampleKbps = float64(obs.BytesReceived) * 8.0 / obs.Window.Seconds() / 1000.0
		e.updateAckedThroughputLocked(sampleKbps)
	}

	coldStarted := false
	if obs.RTT > 0 {
		coldStarted = e.observeRTTLocked(now, obs.RTT)
	}

	var dt time.Duration
	if coldStarted {
		e.lastFeedbackAt = now
	} else {
		dt = consumeRateStep(now, &e.lastFeedbackAt)
	}

	if obs.FramesDropped > 0 {
		if e.isViewerBacklogDropLocked(obs) {
			e.overusing, e.lastOveruseAt = true, now
		} else {
			e.applyLossDropLocked(now, sampleKbps)
		}
	}
	if !coldStarted {
		e.updateDelayTrackLocked(now, obs, dt)
	}
	if obs.FramesDropped == 0 {
		e.recoverLossTrackLocked(now, dt)
	}
	return e.snapshotLocked(now)
}

func (e *BandwidthEstimator) ObserveSend(obs SendObservation) BWESnapshot {
	e.mu.Lock()
	defer e.mu.Unlock()

	now := e.cfg.Now()
	highQueue := obs.QueueCapacity > 0 && obs.QueuedFrames >= max(1, (obs.QueueCapacity*3+3)/4)
	if highQueue {
		e.queueCongested = true
		e.lastQueueCongestedAt = now
	} else if obs.QueueCapacity > 0 && obs.QueuedFrames <= obs.QueueCapacity/4 {
		e.queueCongested = false
	}

	if obs.DroppedFrames > 0 {
		e.applyLossDropLocked(now, 0)
	}

	if e.hasFeedback {
		return e.snapshotLocked(now)
	}
	e.updateSenderOnlyLocked(now, obs, highQueue)
	return e.snapshotLocked(now)
}

func (e *BandwidthEstimator) OnTransportUpgrade() {
	e.mu.Lock()
	defer e.mu.Unlock()

	e.coldStartPending, e.hasRTT, e.overusing, e.queueCongested = true, false, false, false
	e.fastPromoteLeft = bweFastPromoteMaxSamples
	e.smoothedRTT, e.minRTT, e.delayTrendMs = 0, 0, 0
	e.rttWindow = e.rttWindow[:0]
	e.overuseThreshMs = bweDefaultOveruseThresh
	e.overuseStreak, e.sendCongestCnt = 0, 0
	e.lastDropAt, e.lastOveruseAt, e.lastQueueCongestedAt, e.lastFeedbackAt = time.Time{}, time.Time{}, time.Time{}, time.Time{}
}

func (e *BandwidthEstimator) Snapshot() BWESnapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.snapshotLocked(e.cfg.Now())
}
func (e *BandwidthEstimator) observeRTTLocked(now time.Time, rtt time.Duration) bool {
	if !e.hasRTT {
		e.hasRTT, e.smoothedRTT, e.minRTT = true, rtt, rtt
		e.rttWindow = append(e.rttWindow[:0], rttSample{at: now, rtt: rtt})
		if !e.coldStartPending {
			return false
		}
		e.coldStartPending = false
		start := e.coldStartKbpsLocked(rtt)
		e.delayTargetKbps, e.lossTargetKbps = start, start
		if rtt < e.cfg.FastRTTThreshold {
			e.fastPromoteLeft = 0
		}
		return true
	}
	e.smoothedRTT = time.Duration(math.Round(bweRTTAlpha*float64(rtt) + (1-bweRTTAlpha)*float64(e.smoothedRTT)))
	e.updateMinRTTWindowLocked(now, rtt)
	if e.fastPromoteLeft > 0 {
		e.fastPromoteLeft--
		if rtt < e.cfg.FastRTTThreshold && e.lastDropAt.IsZero() && !e.overusing && !e.queueCongested {
			fast := clampInt(bweColdStartFastKbps, e.cfg.MinKbps, e.cfg.MaxKbps)
			if e.delayTargetKbps < fast {
				e.delayTargetKbps, e.lossTargetKbps = fast, max(e.lossTargetKbps, fast)
				e.smoothedRTT = rtt
				e.fastPromoteLeft = 0
				return true
			}
		}
	}
	return false
}
func (e *BandwidthEstimator) coldStartKbpsLocked(rtt time.Duration) int {
	switch {
	case rtt < e.cfg.FastRTTThreshold:
		return clampInt(bweColdStartFastKbps, e.cfg.MinKbps, e.cfg.MaxKbps)
	case rtt <= e.cfg.SlowRTTThreshold:
		return clampInt(bweColdStartNormalKbps, e.cfg.MinKbps, e.cfg.MaxKbps)
	default:
		return clampInt(bweColdStartSlowKbps, e.cfg.MinKbps, e.cfg.MaxKbps)
	}
}

func (e *BandwidthEstimator) updateMinRTTWindowLocked(now time.Time, rtt time.Duration) {
	cutoff := now.Add(-e.cfg.MinRTTWindow)
	e.rttWindow = append(e.rttWindow, rttSample{at: now, rtt: rtt})

	keep := 0
	minVal := rtt
	for _, s := range e.rttWindow {
		if s.at.Before(cutoff) {
			continue
		}
		e.rttWindow[keep] = s
		keep++
		if s.rtt < minVal {
			minVal = s.rtt
		}
	}
	e.rttWindow = e.rttWindow[:keep]
	e.minRTT = minVal
}

func (e *BandwidthEstimator) updateAckedThroughputLocked(sampleKbps float64) {
	if e.ackedKbps <= 0 {
		e.ackedKbps = sampleKbps
		return
	}
	e.ackedKbps = bweThroughputAlpha*sampleKbps + (1-bweThroughputAlpha)*e.ackedKbps
}

func (e *BandwidthEstimator) updateDelayTrackLocked(now time.Time, obs NetworkFeedbackObservation, dt time.Duration) {
	deltaMs := float64(obs.QueueDelayDelta) / float64(time.Millisecond)
	e.delayTrendMs = bweDelayTrendAlpha*deltaMs + (1-bweDelayTrendAlpha)*e.delayTrendMs

	rttInflationMs := 0.0
	minRTTMs := float64(e.minRTT) / float64(time.Millisecond)
	if e.hasRTT && obs.RTT > e.minRTT {
		rttInflationMs = float64(obs.RTT-e.minRTT) / float64(time.Millisecond)
	}

	delaySignal := (obs.QueueDelayDelta > 0 && e.delayTrendMs >= e.overuseThreshMs) ||
		(e.hasRTT && rttInflationMs >= max(25.0, minRTTMs*0.5))
	severeInflation := e.hasRTT && rttInflationMs >= max(45.0, minRTTMs*1.5)
	backlogPressure := obs.RenderBacklog >= bweBacklogThreshold

	if delaySignal || backlogPressure {
		e.overuseStreak++
		if e.overuseStreak >= 2 || severeInflation {
			e.overusing = true
			e.lastOveruseAt = now
			if backlogPressure && !delaySignal && !severeInflation {
				e.reduceForViewerBacklogLocked()
				return
			}
			e.reduceDelayTargetLocked(severeInflation || e.queueCongested || e.overuseStreak >= 3)
			return
		}
		return
	}

	e.adaptOveruseThresholdLocked(math.Abs(e.delayTrendMs))
	if rttInflationMs < max(20.0, minRTTMs*0.4) {
		e.overuseStreak = 0
		e.overusing = false
	}
	if !e.overusing && dt > 0 {
		e.increaseDelayTargetLocked(dt)
	}
}

func (e *BandwidthEstimator) adaptOveruseThresholdLocked(absTrendMs float64) {
	if absTrendMs < e.overuseThreshMs {
		e.overuseThreshMs = max(bweMinOveruseThresh, e.overuseThreshMs-0.25)
		return
	}
	e.overuseThreshMs = min(bweMaxOveruseThresh, e.overuseThreshMs+0.5)
}
func (e *BandwidthEstimator) fastFloorKbpsLocked() int {
	return min(bweFastMinKbps, int(math.Round(float64(e.cfg.MaxKbps)*0.75)))
}

func (e *BandwidthEstimator) isViewerBacklogDropLocked(obs NetworkFeedbackObservation) bool {
	return obs.RenderBacklog >= bweBacklogThreshold && e.hasRTT &&
		e.minRTT < e.cfg.FastRTTThreshold && obs.RTT > 0 && obs.RTT <= e.minRTT+25*time.Millisecond
}

func (e *BandwidthEstimator) reduceForViewerBacklogLocked() {
	floor := e.cfg.MinKbps
	if e.hasRTT && e.minRTT < e.cfg.FastRTTThreshold {
		floor = e.fastFloorKbpsLocked()
	}
	next := int(math.Round(float64(e.delayTargetKbps) * 0.90))
	e.delayTargetKbps = clampInt(max(next, floor), e.cfg.MinKbps, e.cfg.MaxKbps)
}
func (e *BandwidthEstimator) reduceDelayTargetLocked(severe bool) {
	next := int(math.Round(float64(e.delayTargetKbps) * 0.85))
	if severe && e.ackedKbps > 0 {
		next = min(next, int(math.Round(e.ackedKbps*0.85)))
	}
	e.delayTargetKbps = clampInt(next, e.cfg.MinKbps, e.cfg.MaxKbps)
}

func (e *BandwidthEstimator) increaseDelayTargetLocked(dt time.Duration) {
	dtSec := dt.Seconds()
	growthRate := 1.35
	if e.hasRTT && e.minRTT < e.cfg.FastRTTThreshold {
		growthRate = 1.45
	}
	next := int(math.Round(float64(e.delayTargetKbps)*math.Pow(growthRate, dtSec) + 400.0*dtSec))
	e.delayTargetKbps = clampInt(next, e.cfg.MinKbps, e.cfg.MaxKbps)
}
func (e *BandwidthEstimator) applyLossDropLocked(now time.Time, sampleKbps float64) {
	e.lastDropAt = now
	next := int(math.Round(float64(e.lossTargetKbps) * 0.75))
	anchor := e.ackedKbps
	if sampleKbps > 0 && (anchor <= 0 || sampleKbps < anchor) {
		anchor = sampleKbps
	}
	if anchor > 0 {
		next = min(next, int(math.Round(anchor*0.85)))
	}
	e.lossTargetKbps = clampInt(next, e.cfg.MinKbps, e.cfg.MaxKbps)
}
func (e *BandwidthEstimator) recoverLossTrackLocked(now time.Time, dt time.Duration) {
	if dt <= 0 || e.queueCongested {
		return
	}
	if !e.lastDropAt.IsZero() && now.Sub(e.lastDropAt) < bweLossRecoveryHold {
		return
	}
	dtSec := dt.Seconds()
	next := int(math.Round(float64(e.lossTargetKbps)*math.Pow(1.50, dtSec) + 500.0*dtSec))
	e.lossTargetKbps = clampInt(next, e.cfg.MinKbps, e.cfg.MaxKbps)
}

func (e *BandwidthEstimator) updateSenderOnlyLocked(now time.Time, obs SendObservation, highQueue bool) {
	congested := obs.DroppedFrames > 0 || highQueue || obs.SendDuration >= defaultSlowSendThreshold
	if congested {
		e.lastSendAt = now
		e.sendCongestCnt++
		if e.sendCongestCnt >= 2 || obs.DroppedFrames > 0 {
			e.overusing = true
			e.lastOveruseAt = now
			next := clampInt(int(math.Round(float64(e.delayTargetKbps)*0.80)), e.cfg.MinKbps, e.cfg.MaxKbps)
			e.delayTargetKbps = next
			e.lossTargetKbps = min(e.lossTargetKbps, next)
		}
		return
	}

	e.sendCongestCnt = 0
	if obs.SendDuration >= defaultSlowSendThreshold/2 {
		return
	}
	e.overusing = false
	dt := consumeRateStep(now, &e.lastSendAt)
	if dt <= 0 {
		return
	}
	legacyCap := clampInt(defaultBWEInitialKbps, e.cfg.MinKbps, e.cfg.MaxKbps)
	dtSec := dt.Seconds()
	step := int(math.Round(float64(e.delayTargetKbps)*math.Pow(1.25, dtSec) + 250.0*dtSec))
	e.delayTargetKbps = min(legacyCap, clampInt(step, e.cfg.MinKbps, e.cfg.MaxKbps))
	e.recoverLossTrackLocked(now, dt)
}

func consumeRateStep(now time.Time, prev *time.Time) time.Duration {
	if prev.IsZero() {
		*prev = now
		return 0
	}
	dt := now.Sub(*prev)
	if dt < bweMinRateUpdateInterval {
		return 0
	}
	*prev = now
	return min(dt, bweMaxRateUpdateInterval)
}

func (e *BandwidthEstimator) snapshotLocked(now time.Time) BWESnapshot {
	est := clampInt(min(e.delayTargetKbps, e.lossTargetKbps), e.cfg.MinKbps, e.cfg.MaxKbps)
	return BWESnapshot{
		EstimatedKbps:       est,
		RTTMs:               roundDurationMs(e.smoothedRTT),
		MinRTTMs:            roundDurationMs(e.minRTT),
		LinkState:           e.classifyLinkStateLocked(now, est),
		Overusing:           e.overusing,
		HasFeedback:         e.hasFeedback,
		DelayTargetKbps:     e.delayTargetKbps,
		LossTargetKbps:      e.lossTargetKbps,
		AckedThroughputKbps: int(math.Round(e.ackedKbps)),
	}
}

func (e *BandwidthEstimator) classifyLinkStateLocked(now time.Time, estKbps int) LinkState {
	recentDrop := !e.lastDropAt.IsZero() && now.Sub(e.lastDropAt) < bweRecentDropHold
	recentQueue := e.queueCongested || (!e.lastQueueCongestedAt.IsZero() && now.Sub(e.lastQueueCongestedAt) < bweQueueCongestHold)
	severeInflation := e.hasRTT && e.minRTT > 0 && e.smoothedRTT-e.minRTT >= max(40*time.Millisecond, e.minRTT)
	if e.overusing || recentDrop || recentQueue || severeInflation || estKbps <= bweCongestedMaxKbps {
		return LinkStateCongested
	}

	recentOveruse := !e.lastOveruseAt.IsZero() && now.Sub(e.lastOveruseAt) < bweRecentOveruseHold
	lowRTT := e.hasRTT && e.minRTT < e.cfg.FastRTTThreshold && e.smoothedRTT <= e.cfg.FastRTTThreshold+10*time.Millisecond
	if e.hasFeedback && lowRTT && !recentOveruse && estKbps >= e.fastFloorKbpsLocked() {
		return LinkStateFast
	}
	return LinkStateNormal
}

func roundDurationMs(d time.Duration) float64 {
	if d <= 0 {
		return 0
	}
	if rounded := math.Round(float64(d)/float64(time.Millisecond)*100) / 100; rounded > 0 {
		return rounded
	}
	return 0.01
}
