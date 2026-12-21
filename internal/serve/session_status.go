package serve

import (
	"cmp"
	"context"
	"sync"
	"time"

	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/transport"
)

const defaultMetricsEmitInterval = 500 * time.Millisecond

type sessionStatusSpec struct {
	sess             transport.Session
	codec            media.Codec
	enc              media.Encoder
	bitrateCtrl      *media.BitrateController
	adaptive         *sessionAdaptive
	slowLoop         *slowLoopController
	quality          media.QualityPreset
	onQualityChanged func(media.QualityPreset)
	cdpProxyAddr     string
	profileDir       string
	metrics          *pipelineMetrics
	metricsInterval  time.Duration
	now              func() time.Time
}

type sessionStatusTracker struct {
	sess             transport.Session
	codec            media.Codec
	enc              media.Encoder
	bitrateCtrl      *media.BitrateController
	adaptive         *sessionAdaptive
	slowLoop         *slowLoopController
	bitrateSetter    media.BitrateSetter
	qualitySetter    media.QualitySetter
	onQualityChanged func(media.QualityPreset)
	cdpProxyAddr     string
	profileDir       string
	metrics          *pipelineMetrics
	metricsInterval  time.Duration
	now              func() time.Time

	mu      sync.Mutex
	quality media.QualityPreset

	sendMu     sync.Mutex
	lastSent   protocol.SessionStatus
	lastSentAt time.Time
	hasSent    bool
}

func newSessionStatusTracker(spec sessionStatusSpec) *sessionStatusTracker {
	quality, err := media.ParseQualityPreset(string(spec.quality))
	if err != nil {
		quality = media.QualityBalanced
	}
	setter, _ := spec.enc.(media.BitrateSetter)
	qSetter, _ := spec.enc.(media.QualitySetter)
	nowFn := spec.now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &sessionStatusTracker{
		sess:             spec.sess,
		codec:            spec.codec,
		enc:              spec.enc,
		bitrateCtrl:      spec.bitrateCtrl,
		adaptive:         spec.adaptive,
		slowLoop:         spec.slowLoop,
		bitrateSetter:    setter,
		qualitySetter:    qSetter,
		onQualityChanged: spec.onQualityChanged,
		cdpProxyAddr:     spec.cdpProxyAddr,
		profileDir:       spec.profileDir,
		metrics:          spec.metrics,
		metricsInterval:  cmp.Or(spec.metricsInterval, defaultMetricsEmitInterval),
		now:              nowFn,
		quality:          quality,
	}
}

func (t *sessionStatusTracker) snapshot() protocol.SessionStatus {
	t.mu.Lock()
	quality := t.quality
	t.mu.Unlock()

	encoder := string(t.codec)
	if provider, ok := t.enc.(media.ActiveEncoderProvider); ok {
		encoder = cmp.Or(provider.ActiveEncoder(), encoder)
	}
	chroma := string(media.ChromaForEncoder(encoder))
	if provider, ok := t.enc.(media.ActiveChromaProvider); ok {
		chroma = string(provider.ActiveChroma())
	}
	var bitrateKbps int
	if t.slowLoop != nil {
		bitrateKbps = t.slowLoop.currentTargetKbps()
	} else if t.bitrateCtrl != nil {
		bitrateKbps = t.bitrateCtrl.TargetKbps()
	}

	status := protocol.SessionStatus{
		Codec:        string(t.codec),
		Encoder:      encoder,
		Chroma:       chroma,
		BitrateKbps:  bitrateKbps,
		Quality:      string(quality),
		CDPProxyAddr: t.cdpProxyAddr,
		ProfileDir:   t.profileDir,
		Pipeline:     t.metrics.snapshot(),
	}
	t.adaptive.applyDiagnostics(&status)
	return status
}

func sessionStatusCoreEqual(a, b protocol.SessionStatus) bool {
	a.Pipeline = nil
	b.Pipeline = nil
	return a == b
}

func (t *sessionStatusTracker) emitInitial(ctx context.Context) error {
	t.sendMu.Lock()
	defer t.sendMu.Unlock()

	status := t.snapshot()
	if err := t.sendLocked(ctx, status); err != nil {
		return err
	}
	t.lastSent = status
	t.lastSentAt = t.now()
	t.hasSent = true
	return nil
}

func (t *sessionStatusTracker) emitIfChanged(ctx context.Context) error {
	t.sendMu.Lock()
	defer t.sendMu.Unlock()

	status := t.snapshot()
	now := t.now()
	if !t.shouldEmitLocked(status, now) {
		return nil
	}
	if err := t.sendLocked(ctx, status); err != nil {
		return err
	}
	t.lastSent = status
	t.lastSentAt = now
	t.hasSent = true
	return nil
}

func (t *sessionStatusTracker) shouldEmitLocked(status protocol.SessionStatus, now time.Time) bool {
	if !t.hasSent || !sessionStatusCoreEqual(status, t.lastSent) {
		return true
	}
	if status.Pipeline == nil || status.Pipeline.Equal(t.lastSent.Pipeline) {
		return false
	}
	if capturePipelineStateChanged(status.Pipeline, t.lastSent.Pipeline) {
		return true
	}
	return now.Sub(t.lastSentAt) >= t.metricsInterval
}

func capturePipelineStateChanged(cur, prev *protocol.PipelineMetrics) bool {
	var curFPS, prevFPS int
	var curScale, prevScale float64
	var curFmt, prevFmt string
	if cur != nil {
		curFPS, curScale, curFmt = cur.TargetFPS, cur.MotionScale, cur.CaptureFormat
	}
	if prev != nil {
		prevFPS, prevScale, prevFmt = prev.TargetFPS, prev.MotionScale, prev.CaptureFormat
	}
	return curFPS != prevFPS || curScale != prevScale || curFmt != prevFmt
}

func (t *sessionStatusTracker) applyStreamSettings(ctx context.Context, settings protocol.StreamSettings) (bool, error) {
	preset, err := media.ParseQualityPreset(settings.Quality)
	if err != nil {
		return false, nil
	}

	t.mu.Lock()
	changed := t.quality != preset
	t.quality = preset
	t.mu.Unlock()
	if t.onQualityChanged != nil {
		t.onQualityChanged(preset)
	}
	if t.slowLoop != nil {
		t.slowLoop.setQuality(preset)
		return changed, t.emitIfChanged(ctx)
	}
	if t.qualitySetter != nil {
		t.qualitySetter.SetQuality(preset)
	}

	if t.bitrateCtrl != nil {
		if target, brChanged := t.bitrateCtrl.SetQuality(preset); brChanged && t.bitrateSetter != nil {
			t.bitrateSetter.SetBitrate(target)
		}
	}
	return changed, t.emitIfChanged(ctx)
}

func (t *sessionStatusTracker) sendLocked(ctx context.Context, status protocol.SessionStatus) error {
	return t.sess.SendControl(ctx, protocol.ControlMessage{
		Type:          protocol.MessageTypeSessionStatus,
		SessionStatus: &status,
	})
}
