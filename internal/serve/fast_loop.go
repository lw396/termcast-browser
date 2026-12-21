package serve

import (
	"cmp"
	"math"
	"sync"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
)

const (
	fastLoopHealthyFPS   = 30
	fastLoopOveruseFPS   = 20
	fastLoopCongestedFPS = 15

	fastLoopHealthyInterval   = 33 * time.Millisecond
	fastLoopOveruseInterval   = 50 * time.Millisecond
	fastLoopCongestedInterval = 67 * time.Millisecond

	fastLoopNormalSettleDelay    = 900 * time.Millisecond
	fastLoopCongestedSettleDelay = 1500 * time.Millisecond

	fastLoopFullScale  = 1.0
	fastLoopMidScale   = 0.75
	fastLoopFloorScale = 0.5

	defaultDeepCongestHold   = 500 * time.Millisecond
	defaultScaleStep1Hold    = 1500 * time.Millisecond
	defaultScaleStep2Hold    = 3000 * time.Millisecond
	defaultFPSRecoverHold    = 300 * time.Millisecond
	defaultScaleRecoverHold  = 1000 * time.Millisecond
	defaultDeepCongestKbps   = 1800
	defaultSevereCongestKbps = 1500
	defaultSevereOveruseKbps = 2500
	fastLoopScaleEpsilon     = 0.001
)

type capturePacer interface {
	SetCapturePacing(chrome.CapturePacing)
}

type fastLoopConfig struct {
	pacer             capturePacer
	adaptive          *sessionAdaptive
	now               func() time.Time
	deepCongestHold   time.Duration
	scaleStep1Hold    time.Duration
	scaleStep2Hold    time.Duration
	fpsRecoverHold    time.Duration
	scaleRecoverHold  time.Duration
	deepCongestKbps   int
	severeCongestKbps int
	severeOveruseKbps int
}

type fastLoopDecision struct {
	targetFPS       int
	allowBoost      bool
	motionScale     float64
	idleSettleDelay time.Duration
}

type fastLoopController struct {
	cfg fastLoopConfig

	mu              sync.Mutex
	targetFPS       int
	allowBoost      bool
	motionScale     float64
	idleSettleDelay time.Duration
	congestedSince  time.Time
	severeSince     time.Time
	healthySince    time.Time
}

func attachFastLoop(adaptive *sessionAdaptive, pacer capturePacer) {
	if adaptive == nil {
		return
	}
	ctrl := newFastLoopController(fastLoopConfig{
		pacer:    pacer,
		adaptive: adaptive,
	})
	adaptive.addSnapshotListener(ctrl.onBWESnapshot)
	adaptive.addUpgradeListener(ctrl.onTransportUpgrade)
}

func newFastLoopController(cfg fastLoopConfig) *fastLoopController {
	norm := normalizeFastLoopConfig(cfg)
	ctrl := &fastLoopController{
		cfg:         norm,
		targetFPS:   fastLoopHealthyFPS,
		allowBoost:  true,
		motionScale: fastLoopFullScale,
	}
	if norm.adaptive != nil {
		norm.adaptive.setCaptureDiagnostics(captureDiagnostics{
			targetFPS:   fastLoopHealthyFPS,
			motionScale: fastLoopFullScale,
		})
	}
	return ctrl
}

func normalizeFastLoopConfig(cfg fastLoopConfig) fastLoopConfig {
	if cfg.now == nil {
		cfg.now = time.Now
	}
	cfg.deepCongestHold = cmp.Or(cfg.deepCongestHold, defaultDeepCongestHold)
	cfg.scaleStep1Hold = cmp.Or(cfg.scaleStep1Hold, defaultScaleStep1Hold)
	cfg.scaleStep2Hold = cmp.Or(cfg.scaleStep2Hold, defaultScaleStep2Hold)
	cfg.fpsRecoverHold = cmp.Or(cfg.fpsRecoverHold, defaultFPSRecoverHold)
	cfg.scaleRecoverHold = cmp.Or(cfg.scaleRecoverHold, defaultScaleRecoverHold)
	cfg.deepCongestKbps = cmp.Or(cfg.deepCongestKbps, defaultDeepCongestKbps)
	cfg.severeCongestKbps = cmp.Or(cfg.severeCongestKbps, defaultSevereCongestKbps)
	cfg.severeOveruseKbps = cmp.Or(cfg.severeOveruseKbps, defaultSevereOveruseKbps)
	return cfg
}

func (c *fastLoopController) onBWESnapshot(snap media.BWESnapshot) {
	if c == nil {
		return
	}
	now := c.cfg.now()

	c.mu.Lock()
	dec, changed := c.evaluateLocked(now, snap)
	c.mu.Unlock()

	if changed {
		c.applyDecision(dec)
	}
}

func (c *fastLoopController) onTransportUpgrade() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.congestedSince = time.Time{}
	c.severeSince = time.Time{}
	c.healthySince = time.Time{}
	dec := fastLoopDecision{
		targetFPS:       fastLoopHealthyFPS,
		allowBoost:      true,
		motionScale:     fastLoopFullScale,
		idleSettleDelay: 0,
	}
	changed := c.commitDecisionLocked(dec)
	c.mu.Unlock()

	if changed {
		c.applyDecision(dec)
	}
}

func (c *fastLoopController) evaluateLocked(now time.Time, snap media.BWESnapshot) (fastLoopDecision, bool) {
	if snap.Overusing || snap.LinkState == media.LinkStateCongested {
		return c.evaluateCongestedLocked(now, snap)
	}
	return c.evaluateHealthyLocked(now, snap)
}

func (c *fastLoopController) evaluateCongestedLocked(now time.Time, snap media.BWESnapshot) (fastLoopDecision, bool) {
	c.healthySince = time.Time{}
	if c.congestedSince.IsZero() {
		c.congestedSince = now
	}

	nextFPS := fastLoopOveruseFPS
	if c.isDeepCongestion(now, snap) {
		nextFPS = fastLoopCongestedFPS
	}
	nextFPS = min(c.targetFPS, nextFPS)

	nextScale := c.motionScale
	if c.isSevereCongestion(snap) {
		nextScale = c.stepMotionScaleLocked(now)
	} else {
		c.severeSince = time.Time{}
	}

	dec := fastLoopDecision{
		targetFPS:       nextFPS,
		allowBoost:      false,
		motionScale:     nextScale,
		idleSettleDelay: fastLoopCongestedSettleDelay,
	}
	return dec, c.commitDecisionLocked(dec)
}

func (c *fastLoopController) evaluateHealthyLocked(now time.Time, snap media.BWESnapshot) (fastLoopDecision, bool) {
	c.congestedSince = time.Time{}
	c.severeSince = time.Time{}
	if c.healthySince.IsZero() {
		c.healthySince = now
	}

	nextFPS := c.targetFPS
	nextScale := c.motionScale
	settleDelay := fastLoopNormalSettleDelay
	if snap.LinkState == media.LinkStateFast {
		nextFPS = fastLoopHealthyFPS
		nextScale = fastLoopFullScale
		settleDelay = 0
	} else {
		healthyDur := now.Sub(c.healthySince)
		if healthyDur >= c.cfg.fpsRecoverHold {
			nextFPS = fastLoopHealthyFPS
		}
		if healthyDur >= c.cfg.scaleRecoverHold {
			nextScale = fastLoopFullScale
		}
	}

	dec := fastLoopDecision{
		targetFPS:       nextFPS,
		allowBoost:      nextFPS >= fastLoopHealthyFPS,
		motionScale:     nextScale,
		idleSettleDelay: settleDelay,
	}
	return dec, c.commitDecisionLocked(dec)
}

func (c *fastLoopController) isDeepCongestion(now time.Time, snap media.BWESnapshot) bool {
	if snap.EstimatedKbps > 0 && snap.EstimatedKbps <= c.cfg.deepCongestKbps {
		return true
	}
	return !c.congestedSince.IsZero() && now.Sub(c.congestedSince) >= c.cfg.deepCongestHold
}

func (c *fastLoopController) isSevereCongestion(snap media.BWESnapshot) bool {
	if snap.LinkState != media.LinkStateCongested {
		return false
	}
	if snap.EstimatedKbps > 0 && snap.EstimatedKbps <= c.cfg.severeCongestKbps {
		return true
	}
	return snap.Overusing && snap.EstimatedKbps > 0 && snap.EstimatedKbps <= c.cfg.severeOveruseKbps
}

func (c *fastLoopController) stepMotionScaleLocked(now time.Time) float64 {
	if c.severeSince.IsZero() {
		c.severeSince = now
	}
	severeDur := now.Sub(c.severeSince)
	if severeDur >= c.cfg.scaleStep2Hold {
		return fastLoopFloorScale
	}
	if severeDur >= c.cfg.scaleStep1Hold {
		return min(c.motionScale, fastLoopMidScale)
	}
	return c.motionScale
}

func (c *fastLoopController) commitDecisionLocked(dec fastLoopDecision) bool {
	changed := dec.targetFPS != c.targetFPS ||
		dec.allowBoost != c.allowBoost ||
		dec.idleSettleDelay != c.idleSettleDelay ||
		math.Abs(dec.motionScale-c.motionScale) > fastLoopScaleEpsilon
	if !changed {
		return false
	}
	c.targetFPS = dec.targetFPS
	c.allowBoost = dec.allowBoost
	c.motionScale = dec.motionScale
	c.idleSettleDelay = dec.idleSettleDelay
	return true
}

func (c *fastLoopController) applyDecision(dec fastLoopDecision) {
	if c.cfg.pacer != nil {
		c.cfg.pacer.SetCapturePacing(chrome.CapturePacing{
			MinFrameInterval:   intervalForTargetFPS(dec.targetFPS),
			AllowInteractBoost: dec.allowBoost,
			MotionScale:        dec.motionScale,
			IdleSettleDelay:    dec.idleSettleDelay,
		})
	}
	if c.cfg.adaptive != nil {
		c.cfg.adaptive.setCaptureDiagnostics(captureDiagnostics{
			targetFPS:   dec.targetFPS,
			motionScale: dec.motionScale,
		})
	}
}

func intervalForTargetFPS(fps int) time.Duration {
	switch {
	case fps <= fastLoopCongestedFPS:
		return fastLoopCongestedInterval
	case fps <= fastLoopOveruseFPS:
		return fastLoopOveruseInterval
	default:
		return fastLoopHealthyInterval
	}
}
