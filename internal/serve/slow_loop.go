package serve

import (
	"sync"

	"github.com/lw396/termcast-browser/internal/media"
)

type slowLoopSpec struct {
	enc         media.Encoder
	bitrateCtrl *media.BitrateController
	adaptive    *sessionAdaptive
	metrics     *pipelineMetrics
	quality     media.QualityPreset
	width       int
	height      int
	ladderCfg   media.TierLadderConfig
}

type slowLoopController struct {
	evalMu        sync.Mutex
	mu            sync.Mutex
	ladder        *media.TierLadder
	profileSetter media.EncoderProfileSetter
	bitrateSetter media.BitrateSetter
	qualitySetter media.QualitySetter
	bitrateCtrl   *media.BitrateController
	adaptive      *sessionAdaptive
	metrics       *pipelineMetrics
	width         int
	height        int
	targetKbps    int
}

func newSlowLoopController(spec slowLoopSpec) *slowLoopController {
	if spec.adaptive == nil {
		return nil
	}

	ladderCfg := spec.ladderCfg
	ladderCfg.Quality = spec.quality
	ladderCfg.Width = spec.width
	ladderCfg.Height = spec.height
	ladder := media.NewTierLadder(ladderCfg)
	initProfile := ladder.Current()

	ctrl := &slowLoopController{
		ladder:      ladder,
		bitrateCtrl: spec.bitrateCtrl,
		adaptive:    spec.adaptive,
		metrics:     spec.metrics,
		width:       spec.width,
		height:      spec.height,
		targetKbps:  initProfile.BitrateKbps,
	}
	if setter, ok := spec.enc.(media.EncoderProfileSetter); ok {
		ctrl.profileSetter = setter
	}
	if setter, ok := spec.enc.(media.BitrateSetter); ok {
		ctrl.bitrateSetter = setter
	}
	if setter, ok := spec.enc.(media.QualitySetter); ok {
		ctrl.qualitySetter = setter
	}

	spec.adaptive.setAdaptiveTier(string(initProfile.Tier))
	spec.adaptive.addSnapshotListener(ctrl.onBWESnapshot)
	spec.adaptive.addUpgradeListener(ctrl.onTransportUpgrade)
	return ctrl
}

func (c *slowLoopController) currentTargetKbps() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.targetKbps
}

func (c *slowLoopController) onTransportUpgrade() {
	if c == nil {
		return
	}
	c.ladder.OnTransportUpgrade()
}

func (c *slowLoopController) onBWESnapshot(snap media.BWESnapshot) {
	if c == nil {
		return
	}
	c.evalMu.Lock()
	defer c.evalMu.Unlock()

	c.mu.Lock()
	w, h := c.width, c.height
	c.mu.Unlock()

	profile, changed := c.ladder.Evaluate(media.TierInput{
		BWE:      snap,
		Width:    w,
		Height:   h,
		EncodeMs: c.metrics.encodeMs(),
	})
	c.adaptive.setAdaptiveTier(string(profile.Tier))
	if !changed {
		return
	}
	c.recordAndApplyProfile(profile)
}

func (c *slowLoopController) updateViewport(width, height int) {
	if c == nil || width <= 0 || height <= 0 {
		return
	}
	c.mu.Lock()
	same := width == c.width && height == c.height
	c.mu.Unlock()
	if same {
		return
	}

	c.evalMu.Lock()
	defer c.evalMu.Unlock()

	c.mu.Lock()
	c.width = width
	c.height = height
	c.mu.Unlock()

	profile, changed := c.ladder.Evaluate(media.TierInput{
		BWE:      c.adaptive.snapshot(),
		Width:    width,
		Height:   height,
		EncodeMs: c.metrics.encodeMs(),
	})
	c.adaptive.setAdaptiveTier(string(profile.Tier))
	if !changed {
		return
	}
	c.recordAndApplyProfile(profile)
}

func (c *slowLoopController) setQuality(preset media.QualityPreset) {
	if c == nil {
		return
	}
	c.evalMu.Lock()
	defer c.evalMu.Unlock()

	if c.bitrateCtrl != nil {
		c.bitrateCtrl.SetQuality(preset)
	}
	profile, _ := c.ladder.SetQuality(preset, c.adaptive.snapshot())
	c.adaptive.setAdaptiveTier(string(profile.Tier))

	c.mu.Lock()
	c.targetKbps = profile.BitrateKbps
	c.mu.Unlock()

	if c.profileSetter != nil {
		c.profileSetter.ApplyEncoderProfile(profile)
		return
	}
	if c.qualitySetter != nil {
		c.qualitySetter.SetQuality(preset)
	}
	if c.bitrateSetter != nil && profile.BitrateKbps > 0 {
		c.bitrateSetter.SetBitrate(profile.BitrateKbps)
	}
}

func (c *slowLoopController) recordAndApplyProfile(profile media.EncoderProfile) {
	c.mu.Lock()
	c.targetKbps = profile.BitrateKbps
	c.mu.Unlock()

	if c.profileSetter != nil {
		c.profileSetter.ApplyEncoderProfile(profile)
		return
	}
	if c.bitrateSetter != nil && profile.BitrateKbps > 0 {
		c.bitrateSetter.SetBitrate(profile.BitrateKbps)
	}
}
