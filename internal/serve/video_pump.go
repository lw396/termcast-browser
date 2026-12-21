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
	metrics          *pipelineMetrics
	statusInterval   time.Duration
	onStatusCheck    func(context.Context) error
}

type sentFrameInfo struct {
	codec       string
	captureWait time.Duration
	hasCapture  bool
	encodeDur   time.Duration
	hasEncode   bool
	sendDur     time.Duration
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

	var statusTick <-chan time.Time
	if p.statusInterval > 0 && p.onStatusCheck != nil {
		ticker := time.NewTicker(p.statusInterval)
		defer ticker.Stop()
		statusTick = ticker.C
	}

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

func (s *videoPumpState) handleCapturedFrame(ctx context.Context, captured chrome.CapturedFrame) error {
	frameCopy := captured
	s.lastFrame = &frameCopy

	var captureWait time.Duration
	hasCapture := !captured.CapturedAt.IsZero()
	if hasCapture {
		captureWait = time.Since(captured.CapturedAt)
	}

	var (
		info sentFrameInfo
		err  error
	)
	if len(captured.PNG) > 0 {
		info, err = sendDirectPNGFrame(ctx, s.pump.sess, captured)
	} else {
		if s.bitrateSetter != nil && (captured.Width != s.lastEncodedW || captured.Height != s.lastEncodedH) {
			if target, changed := s.pump.bitrateCtrl.Observe(media.SendObservation{
				Width:  captured.Width,
				Height: captured.Height,
			}); changed {
				s.bitrateSetter.SetBitrate(target)
			}
		}
		info, err = encodeAndSendFrame(ctx, s.pump.sess, s.pump.enc, captured)
		if err == nil {
			s.lastEncodedW = captured.Width
			s.lastEncodedH = captured.Height
		}
	}
	if err != nil {
		return err
	}

	stats, droppedDelta := s.observeSendStats(captured, info.sendDur)
	info.captureWait = captureWait
	info.hasCapture = hasCapture
	s.recordMetrics(info, stats)
	if droppedDelta > 0 && s.keyRequester != nil && !s.recoverPending {
		s.recoverPending = true
		s.recoverTimer.Reset(dropRecoverDelay)
	}
	if s.pump.onStatusCheck != nil {
		return s.pump.onStatusCheck(ctx)
	}
	return nil
}

func (s *videoPumpState) reencodeKeyFrame(ctx context.Context) error {
	s.recoverPending = false
	s.recoverTimer.Stop()
	if s.keyRequester == nil {
		return nil
	}
	s.keyRequester.RequestKeyFrame()
	if s.lastFrame == nil {
		return nil
	}
	var (
		info sentFrameInfo
		err  error
	)
	if len(s.lastFrame.PNG) > 0 {
		info, err = sendDirectPNGFrame(ctx, s.pump.sess, *s.lastFrame)
	} else {
		info, err = encodeAndSendFrame(ctx, s.pump.sess, s.pump.enc, *s.lastFrame)
	}
	if err != nil {
		return err
	}
	var stats transport.VideoSendStats
	if s.statsProvider != nil {
		stats = s.statsProvider.VideoSendStats()
		s.prevDropped = stats.DroppedFrames
	}
	s.recordMetrics(info, stats)
	if s.pump.onStatusCheck != nil {
		return s.pump.onStatusCheck(ctx)
	}
	return nil
}

func (s *videoPumpState) recordMetrics(info sentFrameInfo, stats transport.VideoSendStats) {
	if s.pump.metrics == nil {
		return
	}
	s.pump.metrics.record(frameMetricSample{
		codec:         info.codec,
		captureWait:   info.captureWait,
		hasCapture:    info.hasCapture,
		encodeDur:     info.encodeDur,
		hasEncode:     info.hasEncode,
		sendDur:       info.sendDur,
		queueDepth:    stats.QueuedFrames,
		queueCapacity: stats.QueueCapacity,
		droppedFrames: stats.DroppedFrames,
	})
}

func (s *videoPumpState) observeSendStats(frame chrome.CapturedFrame, sendDur time.Duration) (transport.VideoSendStats, uint64) {
	obs := media.SendObservation{
		Width:        frame.Width,
		Height:       frame.Height,
		SendDuration: sendDur,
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
	return stats, droppedDelta
}

func sendDirectPNGFrame(ctx context.Context, sess transport.Session, captured chrome.CapturedFrame) (sentFrameInfo, error) {
	sendStart := time.Now()
	err := sess.SendVideo(ctx, transport.VideoPacket{
		Codec:     string(media.CodecPNG),
		Data:      captured.PNG,
		Timestamp: captured.Timestamp,
		KeyFrame:  true,
	})
	return sentFrameInfo{
		codec:   string(media.CodecPNG),
		sendDur: time.Since(sendStart),
	}, err
}

func encodeAndSendFrame(ctx context.Context, sess transport.Session, enc media.Encoder, captured chrome.CapturedFrame) (sentFrameInfo, error) {
	encodeStart := time.Now()
	pkt, err := enc.Encode(&media.Frame{
		Width:     captured.Width,
		Height:    captured.Height,
		Stride:    captured.Width * 4,
		Format:    media.PixelFormatRGBA,
		Data:      captured.Data,
		Timestamp: captured.Timestamp,
	})
	encodeDur := time.Since(encodeStart)
	if err != nil {
		return sentFrameInfo{}, err
	}
	sendStart := time.Now()
	err = sess.SendVideo(ctx, transport.VideoPacket{
		Codec:     string(pkt.Codec),
		Data:      pkt.Data,
		Timestamp: pkt.Timestamp,
		KeyFrame:  pkt.KeyFrame,
	})
	return sentFrameInfo{
		codec:     string(pkt.Codec),
		encodeDur: encodeDur,
		hasEncode: true,
		sendDur:   time.Since(sendStart),
	}, err
}
