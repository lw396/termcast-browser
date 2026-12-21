package serve

import (
	"context"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/transport"
)

const (
	minPLIInterval   = 150 * time.Millisecond
	dropRecoverDelay = 120 * time.Millisecond
)

type framePump struct {
	sess             transport.Session
	frames           <-chan chrome.CapturedFrame
	enc              media.Encoder
	keyFrameRequests <-chan struct{}
	pliRequests      <-chan struct{}
	bitrateCtrl      *media.BitrateController
	tileDiff         bool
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
	statsProvider  transport.VideoSendStatsProvider
	bitrateSetter  media.BitrateSetter
	lastFrame      *chrome.CapturedFrame
	lastEncodedW   int
	lastEncodedH   int
	lastPLI        time.Time
	prevDropped    uint64
	recoverTimer   *time.Timer
	recoverPending bool
}

func newVideoPumpState(p framePump) *videoPumpState {
	st := &videoPumpState{
		pump:         p,
		tile:         newTilePump(p.tileDiff),
		recoverTimer: time.NewTimer(time.Hour),
	}
	st.recoverTimer.Stop()
	if req, ok := p.enc.(media.KeyFrameRequester); ok {
		st.keyRequester = req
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
	defer st.recoverTimer.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-p.keyFrameRequests:
			if err := st.reencodeKeyFrame(ctx); err != nil {
				return err
			}
		case <-p.pliRequests:
			if time.Since(st.lastPLI) < minPLIInterval {
				continue
			}
			st.lastPLI = time.Now()
			if err := st.reencodeKeyFrame(ctx); err != nil {
				return err
			}
		case <-st.recoverTimer.C:
			if !st.recoverPending {
				continue
			}
			if err := st.reencodeKeyFrame(ctx); err != nil {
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

type frameDispatchResult struct {
	sendDur time.Duration
	sent    bool
}

func (s *videoPumpState) handleCapturedFrame(ctx context.Context, captured chrome.CapturedFrame) error {
	res, err := s.dispatchCapturedFrame(ctx, captured)
	if err != nil || !res.sent {
		return err
	}

	droppedDelta := s.observeSendStats(captured, res.sendDur)
	if droppedDelta > 0 && len(captured.PNG) == 0 {
		s.tile.invalidate()
	}
	if droppedDelta > 0 && s.keyRequester != nil && !s.recoverPending {
		s.recoverPending = true
		s.recoverTimer.Reset(dropRecoverDelay)
	}
	if s.pump.onStatusCheck != nil {
		return s.pump.onStatusCheck(ctx)
	}
	return nil
}

func (s *videoPumpState) dispatchCapturedFrame(ctx context.Context, captured chrome.CapturedFrame) (frameDispatchResult, error) {
	if len(captured.PNG) > 0 {
		frameCopy := captured
		s.lastFrame = &frameCopy
		sendDur, err := sendDirectPNGFrame(ctx, s.pump.sess, captured)
		if err != nil {
			return frameDispatchResult{}, err
		}
		s.tile.onPNGAnchor(captured.PNG)
		return frameDispatchResult{sendDur: sendDur, sent: true}, nil
	}

	decision := s.tile.tryEncodeFrame(captured)
	if decision.handled {
		if decision.packet == nil {
			return frameDispatchResult{}, nil
		}
		frameCopy := captured
		s.lastFrame = &frameCopy
		sendDur, err := sendEncodedPacket(ctx, s.pump.sess, decision.packet)
		return frameDispatchResult{sendDur: sendDur, sent: err == nil}, err
	}

	frameCopy := captured
	s.lastFrame = &frameCopy
	if decision.needVideoKey && s.keyRequester != nil {
		s.keyRequester.RequestKeyFrame()
	}
	sendDur, err := s.encodeAndSendVideo(ctx, captured)
	return frameDispatchResult{sendDur: sendDur, sent: err == nil}, err
}

func (s *videoPumpState) encodeAndSendVideo(ctx context.Context, captured chrome.CapturedFrame) (time.Duration, error) {
	if s.bitrateSetter != nil && (captured.Width != s.lastEncodedW || captured.Height != s.lastEncodedH) {
		if target, changed := s.pump.bitrateCtrl.Observe(media.SendObservation{
			Width:  captured.Width,
			Height: captured.Height,
		}); changed {
			s.bitrateSetter.SetBitrate(target)
		}
	}
	sendDur, err := encodeAndSendFrame(ctx, s.pump.sess, s.pump.enc, captured)
	if err == nil {
		s.lastEncodedW = captured.Width
		s.lastEncodedH = captured.Height
	}
	return sendDur, err
}

func (s *videoPumpState) reencodeKeyFrame(ctx context.Context) error {
	s.recoverPending = false
	s.recoverTimer.Stop()
	if s.keyRequester == nil {
		return nil
	}
	s.keyRequester.RequestKeyFrame()
	if s.lastFrame == nil {
		s.tile.invalidate()
		return nil
	}
	if len(s.lastFrame.PNG) > 0 {
		if _, err := sendDirectPNGFrame(ctx, s.pump.sess, *s.lastFrame); err != nil {
			return err
		}
		s.tile.onPNGAnchor(s.lastFrame.PNG)
	} else {
		s.tile.invalidate()
		if _, err := encodeAndSendFrame(ctx, s.pump.sess, s.pump.enc, *s.lastFrame); err != nil {
			return err
		}
	}
	if s.statsProvider != nil {
		s.prevDropped = s.statsProvider.VideoSendStats().DroppedFrames
	}
	if s.pump.onStatusCheck != nil {
		return s.pump.onStatusCheck(ctx)
	}
	return nil
}

func (s *videoPumpState) observeSendStats(frame chrome.CapturedFrame, sendDur time.Duration) uint64 {
	obs := media.SendObservation{
		Width:        frame.Width,
		Height:       frame.Height,
		SendDuration: sendDur,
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

func encodeAndSendFrame(ctx context.Context, sess transport.Session, enc media.Encoder, captured chrome.CapturedFrame) (time.Duration, error) {
	pkt, err := enc.Encode(&media.Frame{
		Width:     captured.Width,
		Height:    captured.Height,
		Stride:    captured.Width * 4,
		Format:    media.PixelFormatRGBA,
		Data:      captured.Data,
		Timestamp: captured.Timestamp,
	})
	if err != nil {
		return 0, err
	}
	return sendEncodedPacket(ctx, sess, pkt)
}
