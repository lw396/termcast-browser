package serve

import (
	"context"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/transport"
)

type framePump struct {
	sess              transport.Session
	frames            <-chan chrome.CapturedFrame
	enc               media.Encoder
	keyFrameRequests  <-chan struct{}
	transportUpgrades <-chan struct{}
	forceKeyRequests  <-chan struct{}
	pliRequests       <-chan struct{}
	anchorRequests    chan<- struct{}
	captureSource     *captureSourceController
	captureResets     <-chan struct{}
	bitrateCtrl       *media.BitrateController
	adaptive          *sessionAdaptive
	metrics           *pipelineMetrics
	statusInterval    time.Duration
	tileDiff          bool
	onStatusCheck     func(context.Context) error
}

type sessionEncoderSpec struct {
	codec   media.Codec
	width   int
	height  int
	quality media.QualityPreset
}

type bitrateInit struct {
	width   int
	height  int
	quality media.QualityPreset
}

type frameSendOutcome struct {
	codec       string
	captureWait time.Duration
	hasCapture  bool
	encodeDur   time.Duration
	hasEncode   bool
	sendDur     time.Duration
	restarted   bool
	keyFrame    bool
	lossless    bool
	sent        bool
}

func resolveInitialVideoSize(vs *ViewingSession, client *chrome.Client) (int, int) {
	if client != nil {
		if focused, ok := client.FocusedPage(); ok && focused.Width > 0 && focused.Height > 0 {
			return focused.Width, focused.Height
		}
	}
	return vs.ClientHello.Viewport.Width, vs.ClientHello.Viewport.Height
}

func (d *Daemon) newSessionEncoder(spec sessionEncoderSpec) (media.Encoder, error) {
	return media.NewEncoder(media.EncoderConfig{
		Codec:       spec.codec,
		Width:       spec.width,
		Height:      spec.height,
		BitrateKbps: media.ViewportBaseBitrateKbpsForQuality(spec.width, spec.height, spec.quality),
		Quality:     spec.quality,
		FFmpegBin:   d.cfg.FFmpegBin,
		HWAccel:     d.cfg.HWAccel,
	})
}

func newSessionBitrateController(enc media.Encoder, init bitrateInit) *media.BitrateController {
	if _, ok := enc.(media.BitrateSetter); !ok {
		return nil
	}
	return media.NewBitrateController(media.BitrateConfig{Quality: init.quality}, init.width, init.height)
}

type videoPumpState struct {
	pump           framePump
	tile           *tilePump
	keyRequester   media.KeyFrameRequester
	keyPrewarmer   media.KeyFramePrewarmer
	restartCounter media.RestartCounter
	statsProvider  transport.VideoSendStatsProvider
	bitrateSetter  media.BitrateSetter
	recovery       *videoRecoveryState
	lastFrame      *chrome.CapturedFrame
	lastEncodedW   int
	lastEncodedH   int
	prevDropped    uint64
}

func newVideoPumpState(p framePump) *videoPumpState {
	st := &videoPumpState{
		pump:     p,
		tile:     newTilePump(p.tileDiff),
		recovery: newVideoRecoveryState(recoveryConfig{}),
	}
	if req, ok := p.enc.(media.KeyFrameRequester); ok {
		st.keyRequester = req
	}
	if pw, ok := p.enc.(media.KeyFramePrewarmer); ok {
		st.keyPrewarmer = pw
	}
	if rc, ok := p.enc.(media.RestartCounter); ok {
		st.restartCounter = rc
	}
	if setter, ok := p.enc.(media.BitrateSetter); ok && p.bitrateCtrl != nil {
		st.bitrateSetter = setter
	}
	if stats, ok := p.sess.(transport.VideoSendStatsProvider); ok {
		st.statsProvider = stats
		st.prevDropped = stats.VideoSendStats().DroppedFrames
	}
	return st
}

func startStatusTicker(interval time.Duration, onCheck func(context.Context) error) (<-chan time.Time, func()) {
	if interval <= 0 || onCheck == nil {
		return nil, func() {}
	}
	ticker := time.NewTicker(interval)
	return ticker.C, ticker.Stop
}

func pumpCapturedFrames(ctx context.Context, p framePump) error {
	st := newVideoPumpState(p)
	defer st.recovery.close()

	statusTick, stopStatus := startStatusTicker(p.statusInterval, p.onStatusCheck)
	defer stopStatus()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-p.transportUpgrades:
			st.pump.adaptive.onTransportUpgrade()
		case <-p.keyFrameRequests:
			st.drainTransportUpgrade()
			if err := st.recoverKeyFrame(ctx, true); err != nil {
				return err
			}
		case <-p.forceKeyRequests:
			if err := st.recoverKeyFrame(ctx, true); err != nil {
				return err
			}
		case <-p.pliRequests:
			if err := st.handlePLI(ctx); err != nil {
				return err
			}
		case <-p.captureResets:
			if err := st.handleCaptureReset(ctx); err != nil {
				return err
			}
		case <-st.recovery.timerCh():
			if !st.recovery.onTimerFired() {
				continue
			}
			if err := st.recoverKeyFrame(ctx, false); err != nil {
				return err
			}
		case <-statusTick:
			if err := p.onStatusCheck(ctx); err != nil {
				return err
			}
		case captured, ok := <-p.frames:
			if !ok {
				return nil
			}
			if err := st.handleCapturedFrame(ctx, captured); err != nil {
				return err
			}
		}
	}
}

func (s *videoPumpState) handlePLI(ctx context.Context) error {
	if s.keyRequester == nil {
		return nil
	}
	if s.recovery.requestPLI(s.isIdleLossless()) != recoveryNow {
		return nil
	}
	s.resetCaptureSource()
	return s.recoverKeyFrame(ctx, false)
}

func (s *videoPumpState) isIdleLossless() bool {
	return s.lastFrame != nil && len(s.lastFrame.PNG) > 0
}

func (s *videoPumpState) handleCapturedFrame(ctx context.Context, captured chrome.CapturedFrame) error {
	var captureWait time.Duration
	hasCapture := !captured.CapturedAt.IsZero()
	if hasCapture {
		captureWait = time.Since(captured.CapturedAt)
	}

	outcome, err := s.sendCapturedFrame(ctx, captured)
	if err != nil || !outcome.sent {
		return err
	}
	outcome.captureWait = captureWait
	outcome.hasCapture = hasCapture
	s.recordFrameOutcome(captured, outcome)
	if s.pump.onStatusCheck != nil {
		return s.pump.onStatusCheck(ctx)
	}
	return nil
}

func (s *videoPumpState) sendCapturedFrame(ctx context.Context, captured chrome.CapturedFrame) (frameSendOutcome, error) {
	if len(captured.PNG) > 0 {
		frameCopy := captured
		s.lastFrame = &frameCopy
		outcome, err := sendDirectPNGFrame(ctx, s.pump.sess, captured, s.pump.adaptive.stampTimestamp(captured.Timestamp))
		if err != nil {
			return frameSendOutcome{}, err
		}
		s.tile.onPNGAnchor(captured.PNG)
		s.syncCaptureSource()
		if s.tile != nil && s.keyPrewarmer != nil {
			s.keyPrewarmer.PrewarmKeyFrame()
		}
		return outcome, nil
	}

	decision := s.tile.tryEncodeFrame(captured)
	if decision.handled {
		if decision.packet == nil {
			return frameSendOutcome{}, nil
		}
		s.syncCaptureSource()
		frameCopy := captured
		s.lastFrame = &frameCopy
		decision.packet.Timestamp = s.pump.adaptive.stampTimestamp(decision.packet.Timestamp)
		return sendTilePacket(ctx, s.pump.sess, decision)
	}

	s.syncCaptureSource()
	frameCopy := captured
	s.lastFrame = &frameCopy
	if s.pump.anchorRequests != nil && s.tile.shouldRequestAnchor(captured) {
		signalNonBlocking(s.pump.anchorRequests)
	}
	if decision.needVideoKey && s.keyRequester != nil {
		s.recovery.forceKeyFrame(s.keyRequester)
	}
	s.syncViewportBitrate(captured)
	outcome, err := s.encodeAndSendFrame(ctx, captured)
	if err == nil && decision.needVideoKey {
		outcome.restarted = true
	}
	return outcome, err
}

func (s *videoPumpState) recordFrameOutcome(frame chrome.CapturedFrame, outcome frameSendOutcome) {
	if outcome.keyFrame {
		s.recovery.noteKeyFrameSent()
		drainSignal(s.pump.pliRequests)
	} else if outcome.lossless {
		s.recovery.noteLosslessSent()
	}

	stats, droppedDelta := s.observeSendStats(frame, outcome)
	s.recordMetrics(outcome, stats)
	if droppedDelta > 0 && !outcome.lossless {
		s.tile.invalidate()
		s.syncCaptureSource()
	}
	if droppedDelta > 0 && !outcome.keyFrame && !outcome.restarted {
		s.recovery.noteDrop(s.keyRequester != nil)
	}
}

func (s *videoPumpState) syncViewportBitrate(captured chrome.CapturedFrame) {
	if s.bitrateSetter == nil || (captured.Width == s.lastEncodedW && captured.Height == s.lastEncodedH) {
		return
	}
	if target, changed := s.pump.bitrateCtrl.UpdateViewport(captured.Width, captured.Height); changed {
		s.bitrateSetter.SetBitrate(target)
	}
}

func (s *videoPumpState) recoverKeyFrame(ctx context.Context, mandatory bool) error {
	s.recovery.cancelPending()
	if s.keyRequester == nil {
		return nil
	}

	if fresh := drainLatestFrame(s.pump.frames); fresh.ok {
		frameCopy := fresh.frame
		s.lastFrame = &frameCopy
	}
	if s.lastFrame == nil {
		s.tile.invalidate()
		s.resetCaptureSource()
		s.armKeyFrame(mandatory)
		return nil
	}
	if len(s.lastFrame.PNG) > 0 {
		if err := s.recoverLosslessFrame(ctx, mandatory); err != nil {
			return err
		}
	} else if err := s.recoverMotionKeyFrame(ctx); err != nil {
		return err
	}
	if s.pump.onStatusCheck != nil {
		return s.pump.onStatusCheck(ctx)
	}
	return nil
}

func (s *videoPumpState) armKeyFrame(mandatory bool) {
	if mandatory {
		s.recovery.forceKeyFrame(s.keyRequester)
		return
	}
	s.recovery.armKeyFrameOnce(s.keyRequester)
}

func (s *videoPumpState) recoverLosslessFrame(ctx context.Context, mandatory bool) error {
	s.armKeyFrame(mandatory)
	outcome, err := sendDirectPNGFrame(ctx, s.pump.sess, *s.lastFrame, s.pump.adaptive.stampTimestamp(s.lastFrame.Timestamp))
	if err != nil {
		return err
	}
	s.tile.onPNGAnchor(s.lastFrame.PNG)
	s.recovery.noteLosslessSent()
	drainSignal(s.pump.pliRequests)
	stats := s.syncDroppedBaseline()
	s.recordMetrics(outcome, stats)
	return nil
}

func (s *videoPumpState) recoverMotionKeyFrame(ctx context.Context) error {
	s.tile.invalidate()
	s.resetCaptureSource()
	s.recovery.noteMotionRecovery()
	s.recovery.forceKeyFrame(s.keyRequester)
	s.syncViewportBitrate(*s.lastFrame)
	outcome, err := s.encodeAndSendFrame(ctx, *s.lastFrame)
	if err != nil {
		return err
	}
	outcome.restarted = true
	s.recovery.noteKeyFrameSent()
	drainSignal(s.pump.pliRequests)
	stats, _ := s.observeSendStats(*s.lastFrame, outcome)
	s.recordMetrics(outcome, stats)
	return nil
}

func (s *videoPumpState) syncDroppedBaseline() transport.VideoSendStats {
	if s.statsProvider == nil {
		return transport.VideoSendStats{}
	}
	stats := s.statsProvider.VideoSendStats()
	s.prevDropped = stats.DroppedFrames
	return stats
}

func (s *videoPumpState) recordMetrics(outcome frameSendOutcome, stats transport.VideoSendStats) {
	if s.pump.metrics == nil {
		return
	}
	s.pump.metrics.record(frameMetricSample{
		codec:         outcome.codec,
		captureWait:   outcome.captureWait,
		hasCapture:    outcome.hasCapture,
		encodeDur:     outcome.encodeDur,
		hasEncode:     outcome.hasEncode,
		sendDur:       outcome.sendDur,
		queueDepth:    stats.QueuedFrames,
		queueCapacity: stats.QueueCapacity,
		droppedFrames: stats.DroppedFrames,
	})
}

func (s *videoPumpState) observeSendStats(frame chrome.CapturedFrame, outcome frameSendOutcome) (transport.VideoSendStats, uint64) {
	obs := media.SendObservation{
		Width:            frame.Width,
		Height:           frame.Height,
		SendDuration:     outcome.sendDur,
		EncoderRestarted: outcome.restarted,
	}
	var (
		stats        transport.VideoSendStats
		droppedDelta uint64
	)
	if s.statsProvider != nil {
		stats = s.statsProvider.VideoSendStats()
		obs.QueuedFrames = stats.QueuedFrames
		obs.QueueCapacity = stats.QueueCapacity
		if stats.DroppedFrames >= s.prevDropped {
			droppedDelta = stats.DroppedFrames - s.prevDropped
		} else {
			droppedDelta = stats.DroppedFrames
		}
		obs.DroppedFrames = droppedDelta
		s.prevDropped = stats.DroppedFrames
	}
	if s.bitrateSetter != nil {
		if target, changed := s.pump.bitrateCtrl.Observe(obs); changed {
			s.bitrateSetter.SetBitrate(target)
		}
	}
	s.pump.adaptive.observeSend(obs)
	return stats, droppedDelta
}

func (s *videoPumpState) drainTransportUpgrade() {
	select {
	case <-s.pump.transportUpgrades:
		s.pump.adaptive.onTransportUpgrade()
	default:
	}
}

func sendDirectPNGFrame(ctx context.Context, sess transport.Session, captured chrome.CapturedFrame, ts time.Duration) (frameSendOutcome, error) {
	sendStart := time.Now()
	err := sess.SendVideo(ctx, transport.VideoPacket{
		Codec:     string(media.CodecPNG),
		Data:      captured.PNG,
		Timestamp: ts,
		KeyFrame:  true,
	})
	return frameSendOutcome{
		codec:    string(media.CodecPNG),
		sendDur:  time.Since(sendStart),
		lossless: true,
		sent:     true,
	}, err
}

func sendTilePacket(ctx context.Context, sess transport.Session, decision tilePumpDecision) (frameSendOutcome, error) {
	sendDur, err := sendEncodedPacket(ctx, sess, decision.packet)
	if err != nil {
		return frameSendOutcome{}, err
	}
	return frameSendOutcome{
		codec:     string(decision.packet.Codec),
		encodeDur: decision.encodeDur,
		hasEncode: true,
		sendDur:   sendDur,
		sent:      true,
	}, nil
}

func sendEncodedPacket(ctx context.Context, sess transport.Session, pkt *media.EncodedPacket) (time.Duration, error) {
	sendStart := time.Now()
	err := sess.SendVideo(ctx, transport.VideoPacket{
		Codec:     string(pkt.Codec),
		Data:      pkt.Data,
		Timestamp: pkt.Timestamp,
		KeyFrame:  pkt.KeyFrame,
	})
	return time.Since(sendStart), err
}

func (s *videoPumpState) encodeAndSendFrame(ctx context.Context, captured chrome.CapturedFrame) (frameSendOutcome, error) {
	var restartsBefore uint64
	if s.restartCounter != nil {
		restartsBefore = s.restartCounter.RestartCount()
	}
	encodeStart := time.Now()
	pkt, err := s.pump.enc.Encode(&media.Frame{
		Width:     captured.Width,
		Height:    captured.Height,
		Stride:    captured.Width * 4,
		Format:    media.PixelFormatRGBA,
		Data:      captured.Data,
		Timestamp: captured.Timestamp,
	})
	encodeDur := time.Since(encodeStart)
	if err != nil {
		return frameSendOutcome{}, err
	}
	restarted := s.restartCounter != nil && s.restartCounter.RestartCount() > restartsBefore
	pkt.Timestamp = s.pump.adaptive.stampTimestamp(pkt.Timestamp)

	sendDur, err := sendEncodedPacket(ctx, s.pump.sess, pkt)
	if err == nil {
		s.lastEncodedW = captured.Width
		s.lastEncodedH = captured.Height
	}
	return frameSendOutcome{
		codec:     string(pkt.Codec),
		encodeDur: encodeDur,
		hasEncode: true,
		sendDur:   sendDur,
		restarted: restarted,
		keyFrame:  pkt.KeyFrame,
		sent:      true,
	}, err
}
