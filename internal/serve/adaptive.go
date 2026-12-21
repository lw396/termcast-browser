package serve

import (
	"slices"
	"sync"
	"time"

	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
)

type sessionState struct {
	mu      sync.Mutex
	quality media.QualityPreset
}

func newSessionState(hello protocol.ClientHello) *sessionState {
	quality, err := media.ParseQualityPreset(hello.Quality)
	if err != nil {
		quality = media.QualityBalanced
	}
	return &sessionState{quality: quality}
}

func (s *sessionState) currentQuality() media.QualityPreset {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.quality
}

func (s *sessionState) setQuality(preset media.QualityPreset) {
	s.mu.Lock()
	s.quality = preset
	s.mu.Unlock()
}

type adaptiveSpec struct {
	codec  media.Codec
	width  int
	height int
	now    func() time.Time
}

type captureDiagnostics struct {
	format          string
	targetFPS       int
	motionScale     float64
	prevMotionScale float64
}

type sessionAdaptive struct {
	bwe          *media.BandwidthEstimator
	now          func() time.Time
	sessionStart time.Time

	mu                sync.Mutex
	hasSample         bool
	lastSentTS        time.Duration
	minValidEchoTS    time.Duration
	adaptiveTier      string
	captureDiag       captureDiagnostics
	snapshotListeners []func(media.BWESnapshot)
	upgradeListeners  []func()
}

func newSessionAdaptive(spec adaptiveSpec) *sessionAdaptive {
	if !spec.codec.IsInterFrame() {
		return nil
	}
	nowFn := spec.now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &sessionAdaptive{
		bwe: media.NewBandwidthEstimator(media.BWEConfig{
			Width:  spec.width,
			Height: spec.height,
			Now:    nowFn,
		}),
		now:          nowFn,
		sessionStart: nowFn().Add(-time.Millisecond),
		captureDiag: captureDiagnostics{
			motionScale:     fastLoopFullScale,
			prevMotionScale: fastLoopFullScale,
		},
	}
}

func (a *sessionAdaptive) setViewport(width, height int) {
	if a == nil || width <= 0 || height <= 0 {
		return
	}
	a.bwe.SetViewport(width, height)
}

func (a *sessionAdaptive) motionScales() (float64, float64) {
	if a == nil {
		return fastLoopFullScale, fastLoopFullScale
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	cur := a.captureDiag.motionScale
	if cur <= 0 {
		cur = fastLoopFullScale
	}
	prev := a.captureDiag.prevMotionScale
	if prev <= 0 {
		prev = cur
	}
	return cur, prev
}

func (a *sessionAdaptive) nextPacketTimestamp() time.Duration {
	if a == nil {
		return 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	ts := max(time.Nanosecond, a.now().Sub(a.sessionStart))
	if ts <= a.minValidEchoTS {
		ts = a.minValidEchoTS + time.Nanosecond
	}
	if ts < a.lastSentTS {
		ts = a.lastSentTS
	}
	a.lastSentTS = ts
	return ts
}

func (a *sessionAdaptive) stampTimestamp(fallback time.Duration) time.Duration {
	if a == nil {
		return fallback
	}
	return a.nextPacketTimestamp()
}

func (a *sessionAdaptive) observeFeedback(fb protocol.NetworkFeedback) media.BWESnapshot {
	if a == nil {
		return media.BWESnapshot{}
	}
	now := a.now()
	echoTS := time.Duration(fb.EchoTimestampNs)

	a.mu.Lock()
	if echoTS > 0 && echoTS <= a.minValidEchoTS {
		a.mu.Unlock()
		return a.bwe.Snapshot()
	}
	a.hasSample = true
	a.mu.Unlock()

	obs := media.NetworkFeedbackObservation{
		RTT:             computeHostRTT(now.Sub(a.sessionStart), echoTS, fb.HoldTimeMs),
		BytesReceived:   fb.BytesReceived,
		FramesReceived:  fb.FramesReceived,
		Window:          msToDuration(fb.WindowMs),
		QueueDelayDelta: msToDuration(fb.RecvDeltaMs - fb.SendDeltaMs),
		RenderBacklog:   fb.RenderBacklog,
		FramesDropped:   fb.FramesDropped,
	}
	snap := a.bwe.ObserveFeedback(obs)
	a.notifySnapshot(snap)
	return snap
}

func (a *sessionAdaptive) observeSend(obs media.SendObservation) media.BWESnapshot {
	if a == nil {
		return media.BWESnapshot{}
	}
	a.mu.Lock()
	a.hasSample = true
	a.mu.Unlock()

	snap := a.bwe.ObserveSend(obs)
	a.notifySnapshot(snap)
	return snap
}

func (a *sessionAdaptive) onTransportUpgrade() {
	if a == nil {
		return
	}
	a.mu.Lock()
	cutoff := max(a.lastSentTS, a.now().Sub(a.sessionStart))
	if cutoff > a.minValidEchoTS {
		a.minValidEchoTS = cutoff
	}
	listeners := slices.Clone(a.upgradeListeners)
	a.mu.Unlock()

	a.bwe.OnTransportUpgrade()
	a.notifySnapshot(a.bwe.Snapshot())
	for _, fn := range listeners {
		fn()
	}
}

func (a *sessionAdaptive) addSnapshotListener(fn func(media.BWESnapshot)) {
	if a == nil || fn == nil {
		return
	}
	a.mu.Lock()
	a.snapshotListeners = append(a.snapshotListeners, fn)
	a.mu.Unlock()
}

func (a *sessionAdaptive) addUpgradeListener(fn func()) {
	if a == nil || fn == nil {
		return
	}
	a.mu.Lock()
	a.upgradeListeners = append(a.upgradeListeners, fn)
	a.mu.Unlock()
}

func (a *sessionAdaptive) snapshot() media.BWESnapshot {
	if a == nil {
		return media.BWESnapshot{}
	}
	return a.bwe.Snapshot()
}

func (a *sessionAdaptive) setAdaptiveTier(tier string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.adaptiveTier = tier
	a.mu.Unlock()
}

func (a *sessionAdaptive) setCaptureDiagnostics(diag captureDiagnostics) {
	if a == nil {
		return
	}
	a.mu.Lock()
	if diag.format != "" {
		a.captureDiag.format = diag.format
	}
	if diag.targetFPS > 0 {
		a.captureDiag.targetFPS = diag.targetFPS
	}
	if diag.motionScale > 0 {
		if a.captureDiag.motionScale > 0 && a.captureDiag.motionScale != diag.motionScale {
			a.captureDiag.prevMotionScale = a.captureDiag.motionScale
		}
		a.captureDiag.motionScale = diag.motionScale
	}
	a.mu.Unlock()
}

func (a *sessionAdaptive) applyDiagnostics(status *protocol.SessionStatus) {
	if a == nil || status == nil {
		return
	}
	a.mu.Lock()
	hasSample := a.hasSample
	tier := a.adaptiveTier
	capDiag := a.captureDiag
	a.mu.Unlock()

	if tier != "" {
		status.AdaptiveTier = tier
	}
	if !hasSample && status.Pipeline == nil {
		return
	}

	snap := a.bwe.Snapshot()
	if snap.LinkState != "" {
		status.LinkState = string(snap.LinkState)
	}
	if status.Pipeline == nil {
		status.Pipeline = &protocol.PipelineMetrics{}
	}
	status.Pipeline.EstimatedKbps = snap.EstimatedKbps
	status.Pipeline.RTTMs = snap.RTTMs
	status.Pipeline.MinRTTMs = snap.MinRTTMs
	status.Pipeline.CaptureFormat = capDiag.format
	status.Pipeline.TargetFPS = capDiag.targetFPS
	status.Pipeline.MotionScale = capDiag.motionScale
}

func (a *sessionAdaptive) notifySnapshot(snap media.BWESnapshot) {
	a.mu.Lock()
	listeners := slices.Clone(a.snapshotListeners)
	a.mu.Unlock()
	for _, fn := range listeners {
		fn(snap)
	}
}

func computeHostRTT(elapsedSinceStart, echoTS time.Duration, holdTimeMs float64) time.Duration {
	if echoTS <= 0 || elapsedSinceStart <= echoTS {
		return 0
	}
	rtt := elapsedSinceStart - echoTS - msToDuration(holdTimeMs)
	if rtt > 0 {
		return rtt
	}
	return time.Microsecond * 100
}

func msToDuration(ms float64) time.Duration {
	return time.Duration(ms * float64(time.Millisecond))
}
