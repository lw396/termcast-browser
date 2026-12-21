package serve

import (
	"context"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/transport"
)

type framePump struct {
	sess             transport.Session
	frames           <-chan chrome.CapturedFrame
	enc              media.Encoder
	keyFrameRequests <-chan struct{}
	pliRequests      <-chan struct{}
	bitrateCtrl      *media.BitrateController
	onStatusCheck    func(context.Context) error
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
	sendDur   time.Duration
	restarted bool
	keyFrame  bool
	lossless  bool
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
	keyRequester   media.KeyFrameRequester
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
		recovery: newVideoRecoveryState(recoveryConfig{}),
	}
	if req, ok := p.enc.(media.KeyFrameRequester); ok {
		st.keyRequester = req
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

func pumpCapturedFrames(ctx context.Context, p framePump) error {
	st := newVideoPumpState(p)
	defer st.recovery.close()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-p.keyFrameRequests:
			if err := st.recoverKeyFrame(ctx, true); err != nil {
				return err
			}
		case <-p.pliRequests:
			if st.keyRequester == nil {
				continue
			}
			if st.recovery.requestPLI(st.isIdleLossless()) == recoveryNow {
				if err := st.recoverKeyFrame(ctx, false); err != nil {
					return err
				}
			}
		case <-st.recovery.timerCh():
			if !st.recovery.onTimerFired() {
				continue
			}
			if err := st.recoverKeyFrame(ctx, false); err != nil {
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

func (s *videoPumpState) isIdleLossless() bool {
	return s.lastFrame != nil && len(s.lastFrame.PNG) > 0
}

func (s *videoPumpState) handleCapturedFrame(ctx context.Context, captured chrome.CapturedFrame) error {
	frameCopy := captured
	s.lastFrame = &frameCopy

	outcome, err := s.sendCapturedFrame(ctx, captured)
	if err != nil {
		return err
	}
	s.recordFrameOutcome(captured, outcome)
	if s.pump.onStatusCheck != nil {
		return s.pump.onStatusCheck(ctx)
	}
	return nil
}

func (s *videoPumpState) sendCapturedFrame(ctx context.Context, captured chrome.CapturedFrame) (frameSendOutcome, error) {
	if len(captured.PNG) > 0 {
		sendDur, err := sendDirectPNGFrame(ctx, s.pump.sess, captured)
		return frameSendOutcome{sendDur: sendDur, lossless: true}, err
	}
	s.syncViewportBitrate(captured)
	return s.encodeAndSendFrame(ctx, captured)
}

func (s *videoPumpState) recordFrameOutcome(frame chrome.CapturedFrame, outcome frameSendOutcome) {
	if outcome.keyFrame {
		s.recovery.noteKeyFrameSent()
		drainSignal(s.pump.pliRequests)
	} else if outcome.lossless {
		s.recovery.noteLosslessSent()
	}

	droppedDelta := s.observeSendStats(frame, outcome)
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
	if _, err := sendDirectPNGFrame(ctx, s.pump.sess, *s.lastFrame); err != nil {
		return err
	}
	s.recovery.noteLosslessSent()
	drainSignal(s.pump.pliRequests)
	s.syncDroppedBaseline()
	return nil
}

func (s *videoPumpState) recoverMotionKeyFrame(ctx context.Context) error {
	s.recovery.forceKeyFrame(s.keyRequester)
	s.syncViewportBitrate(*s.lastFrame)
	outcome, err := s.encodeAndSendFrame(ctx, *s.lastFrame)
	if err != nil {
		return err
	}
	outcome.restarted = true
	s.recovery.noteKeyFrameSent()
	drainSignal(s.pump.pliRequests)
	s.observeSendStats(*s.lastFrame, outcome)
	return nil
}

func (s *videoPumpState) syncDroppedBaseline() {
	if s.statsProvider != nil {
		s.prevDropped = s.statsProvider.VideoSendStats().DroppedFrames
	}
}

func (s *videoPumpState) observeSendStats(frame chrome.CapturedFrame, outcome frameSendOutcome) uint64 {
	obs := media.SendObservation{
		Width:            frame.Width,
		Height:           frame.Height,
		SendDuration:     outcome.sendDur,
		EncoderRestarted: outcome.restarted,
	}
	var droppedDelta uint64
	if s.statsProvider != nil {
		st := s.statsProvider.VideoSendStats()
		obs.QueuedFrames = st.QueuedFrames
		obs.QueueCapacity = st.QueueCapacity
		if st.DroppedFrames >= s.prevDropped {
			droppedDelta = st.DroppedFrames - s.prevDropped
		} else {
			droppedDelta = st.DroppedFrames
		}
		obs.DroppedFrames = droppedDelta
		s.prevDropped = st.DroppedFrames
	}
	if s.bitrateSetter != nil {
		if target, changed := s.pump.bitrateCtrl.Observe(obs); changed {
			s.bitrateSetter.SetBitrate(target)
		}
	}
	return droppedDelta
}

func sendDirectPNGFrame(ctx context.Context, sess transport.Session, captured chrome.CapturedFrame) (time.Duration, error) {
	sendStart := time.Now()
	err := sess.SendVideo(ctx, transport.VideoPacket{
		Codec:     string(media.CodecPNG),
		Data:      captured.PNG,
		Timestamp: captured.Timestamp,
		KeyFrame:  true,
	})
	return time.Since(sendStart), err
}

func (s *videoPumpState) encodeAndSendFrame(ctx context.Context, captured chrome.CapturedFrame) (frameSendOutcome, error) {
	var restartsBefore uint64
	if s.restartCounter != nil {
		restartsBefore = s.restartCounter.RestartCount()
	}
	pkt, err := s.pump.enc.Encode(&media.Frame{
		Width:     captured.Width,
		Height:    captured.Height,
		Stride:    captured.Width * 4,
		Format:    media.PixelFormatRGBA,
		Data:      captured.Data,
		Timestamp: captured.Timestamp,
	})
	if err != nil {
		return frameSendOutcome{}, err
	}
	restarted := s.restartCounter != nil && s.restartCounter.RestartCount() > restartsBefore

	sendStart := time.Now()
	err = s.pump.sess.SendVideo(ctx, transport.VideoPacket{
		Codec:     string(pkt.Codec),
		Data:      pkt.Data,
		Timestamp: pkt.Timestamp,
		KeyFrame:  pkt.KeyFrame,
	})
	sendDur := time.Since(sendStart)
	if err == nil {
		s.lastEncodedW = captured.Width
		s.lastEncodedH = captured.Height
	}
	return frameSendOutcome{
		sendDur:   sendDur,
		restarted: restarted,
		keyFrame:  pkt.KeyFrame,
	}, err
}
