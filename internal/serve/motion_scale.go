package serve

import (
	"bytes"
	"context"
	"image"
	"image/draw"
	"image/png"
	"math"
	"time"
	"unsafe"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
)

const (
	motionScaleMatchTolerancePx = 2
	idlePNGNoFeedbackMaxBytes   = 180 * 1024
	idlePNGFastMaxWireMs        = 1500.0
	idlePNGConstrainedMaxWireMs = 450.0
	idlePNGMinEstimateKbps      = 300

	wirePacerTargetBacklog     = 150 * time.Millisecond
	wirePacerMaxWait           = 320 * time.Millisecond
	wirePacerMaxTrackedBacklog = 1200 * time.Millisecond
	wirePacerMaxActiveKbps     = 3500
)

type rgbaFrame struct {
	width  int
	height int
	data   []byte
}

type rgbaDims struct {
	width  int
	height int
}

type bilinearXSample struct {
	x0 int
	x1 int
	fx int
}

func scaleRGBABilinear(dst []byte, src rgbaFrame, target rgbaDims) []byte {
	if target.width <= 0 || target.height <= 0 {
		return src.data
	}
	if src.width == target.width && src.height == target.height {
		return src.data
	}
	if src.width <= 0 || src.height <= 0 || len(src.data) < src.width*src.height*4 {
		return src.data
	}

	needed := target.width * target.height * 4
	if cap(dst) < needed || bytesOverlap(dst[:needed], src.data) {
		dst = make([]byte, needed)
	} else {
		dst = dst[:needed]
	}

	xSamples := buildBilinearXTable(src.width, target.width)
	scaleY := float64(src.height) / float64(target.height)
	srcMaxY := src.height - 1
	srcStride := src.width * 4
	dstStride := target.width * 4

	for dy := range target.height {
		sy := clampFloat((float64(dy)+0.5)*scaleY-0.5, 0, float64(srcMaxY))
		y0 := int(sy)
		y1 := min(y0+1, srcMaxY)
		fy := int(math.Round((sy - float64(y0)) * 256.0))
		row0 := src.data[y0*srcStride : y0*srcStride+srcStride]
		row1 := src.data[y1*srcStride : y1*srcStride+srcStride]
		blendBilinearRow(dst[dy*dstStride:dy*dstStride+dstStride], rowBlendRows{row0: row0, row1: row1, fy: fy}, xSamples)
	}
	return dst
}

func buildBilinearXTable(srcW, dstW int) []bilinearXSample {
	table := make([]bilinearXSample, dstW)
	scaleX := float64(srcW) / float64(dstW)
	srcMaxX := srcW - 1
	for dx := range dstW {
		sx := clampFloat((float64(dx)+0.5)*scaleX-0.5, 0, float64(srcMaxX))
		x0 := int(sx)
		x1 := min(x0+1, srcMaxX)
		table[dx] = bilinearXSample{
			x0: x0 * 4,
			x1: x1 * 4,
			fx: int(math.Round((sx - float64(x0)) * 256.0)),
		}
	}
	return table
}

type rowBlendRows struct {
	row0 []byte
	row1 []byte
	fy   int
}

func blendBilinearRow(dstRow []byte, src rowBlendRows, xSamples []bilinearXSample) {
	invY := 256 - src.fy
	for dx, xs := range xSamples {
		invX := 256 - xs.fx
		w00 := invX * invY
		w10 := xs.fx * invY
		w01 := invX * src.fy
		w11 := xs.fx * src.fy
		dstOff := dx * 4
		for ch := range 4 {
			v := int(src.row0[xs.x0+ch])*w00 +
				int(src.row0[xs.x1+ch])*w10 +
				int(src.row1[xs.x0+ch])*w01 +
				int(src.row1[xs.x1+ch])*w11
			dstRow[dstOff+ch] = byte((v + 32768) >> 16)
		}
	}
}

func isMotionScaledToEncoder(captured chrome.CapturedFrame, encDims rgbaDims, adaptive *sessionAdaptive) bool {
	if encDims.width <= 0 || encDims.height <= 0 {
		return false
	}
	if captured.Width == encDims.width && captured.Height == encDims.height {
		return false
	}
	if captured.MotionScaled && (captured.Width < encDims.width || captured.Height < encDims.height) {
		return true
	}
	curScale, prevScale := adaptive.motionScales()
	if curScale < fastLoopFullScale && scaledDimsMatch(captured, encDims, curScale) {
		return true
	}
	return prevScale < fastLoopFullScale && scaledDimsMatch(captured, encDims, prevScale)
}

func scaledDimsMatch(captured chrome.CapturedFrame, base rgbaDims, scale float64) bool {
	if scale <= 0 || scale >= fastLoopFullScale {
		return false
	}
	wantW := max(1, int(math.Round(float64(base.width)*scale)))
	wantH := max(1, int(math.Round(float64(base.height)*scale)))
	dw := captured.Width - wantW
	if dw < 0 {
		dw = -dw
	}
	dh := captured.Height - wantH
	if dh < 0 {
		dh = -dh
	}
	return dw <= motionScaleMatchTolerancePx && dh <= motionScaleMatchTolerancePx
}

func clampFloat(v, lo, hi float64) float64 {
	return min(max(v, lo), hi)
}

func bytesOverlap(a, b []byte) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	aStart := uintptr(unsafe.Pointer(&a[0]))
	aEnd := uintptr(unsafe.Pointer(&a[len(a)-1]))
	bStart := uintptr(unsafe.Pointer(&b[0]))
	bEnd := uintptr(unsafe.Pointer(&b[len(b)-1]))
	return aStart <= bEnd && bStart <= aEnd
}

func (s *videoPumpState) encodePreparedMotionFrame(ctx context.Context, captured chrome.CapturedFrame) (frameSendOutcome, error) {
	encFrame, motionScaled := s.prepareMotionFrame(captured)
	if !motionScaled {
		s.syncViewportBitrate(encFrame.Width, encFrame.Height)
	}
	return s.encodeAndSendFrame(ctx, encFrame)
}

func (s *videoPumpState) prepareMotionFrame(captured chrome.CapturedFrame) (media.Frame, bool) {
	encDims := rgbaDims{width: s.lastEncodedW, height: s.lastEncodedH}
	if isMotionScaledToEncoder(captured, encDims, s.pump.adaptive) {
		scaled := scaleRGBABilinear(s.scaleBuf, rgbaFrame{
			width:  captured.Width,
			height: captured.Height,
			data:   captured.Data,
		}, encDims)
		if len(scaled) == encDims.width*encDims.height*4 && (len(captured.Data) == 0 || &scaled[0] != &captured.Data[0]) {
			s.scaleBuf = scaled
		}
		return media.Frame{
			Width:     encDims.width,
			Height:    encDims.height,
			Stride:    encDims.width * 4,
			Format:    media.PixelFormatRGBA,
			Data:      scaled,
			Timestamp: captured.Timestamp,
		}, true
	}
	return media.Frame{
		Width:     captured.Width,
		Height:    captured.Height,
		Stride:    captured.Width * 4,
		Format:    media.PixelFormatRGBA,
		Data:      captured.Data,
		Timestamp: captured.Timestamp,
	}, false
}

func pngFitsWireBudget(pngBytes int, adaptive *sessionAdaptive) bool {
	if adaptive == nil || pngBytes <= 0 {
		return true
	}
	snap := adaptive.snapshot()
	if !snap.HasFeedback {
		return pngBytes <= idlePNGNoFeedbackMaxBytes
	}
	estKbps := max(snap.EstimatedKbps, idlePNGMinEstimateKbps)
	wireMs := float64(pngBytes*8) / float64(estKbps)
	if snap.LinkState == media.LinkStateFast {
		return wireMs <= idlePNGFastMaxWireMs
	}
	return wireMs <= idlePNGConstrainedMaxWireMs
}

func canRequestTileAnchor(adaptive *sessionAdaptive) bool {
	if adaptive == nil {
		return true
	}
	return adaptive.snapshot().LinkState == media.LinkStateFast
}

func (s *videoPumpState) handleDirectPNGFrame(ctx context.Context, captured chrome.CapturedFrame) (frameSendOutcome, error) {
	if s.lastFrame != nil && len(s.lastFrame.PNG) > 0 && bytes.Equal(s.lastFrame.PNG, captured.PNG) {
		return frameSendOutcome{}, nil
	}
	if !pngFitsWireBudget(len(captured.PNG), s.pump.adaptive) {
		return s.refineOversizedPNGViaVideo(ctx, captured)
	}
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

func (s *videoPumpState) refineOversizedPNGViaVideo(ctx context.Context, captured chrome.CapturedFrame) (frameSendOutcome, error) {
	// On slow/congested links where a full-viewport lossless PNG would stall the wire for seconds,
	// skip sending the raw PNG. If the previous motion frame was downscaled, encode one full-res
	// inter-frame refinement so static text still snaps back to native clarity without head-of-line blocking.
	if s.lastFrame == nil || !s.lastFrame.MotionScaled {
		return frameSendOutcome{}, nil
	}
	rgba, w, h, err := decodePNGToRGBA(captured.PNG)
	if err != nil {
		return frameSendOutcome{}, nil
	}
	refined := chrome.CapturedFrame{
		Width:        w,
		Height:       h,
		Data:         rgba,
		SourceFormat: captured.SourceFormat,
		Timestamp:    captured.Timestamp,
		CapturedAt:   captured.CapturedAt,
	}
	s.lastFrame = &refined
	return s.encodePreparedMotionFrame(ctx, refined)
}

func decodePNGToRGBA(raw []byte) ([]byte, int, int, error) {
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, 0, 0, err
	}
	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(dst, dst.Bounds(), img, bounds.Min, draw.Src)
	return dst.Pix, w, h, nil
}

type wireDrainPacer struct {
	drainUntil time.Time
	now        func() time.Time
}

func (p *wireDrainPacer) nowTime() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

func (p *wireDrainPacer) reset() {
	p.drainUntil = time.Time{}
}

func shouldPaceWire(adaptive *sessionAdaptive) (media.BWESnapshot, bool) {
	if adaptive == nil {
		return media.BWESnapshot{}, false
	}
	snap := adaptive.snapshot()
	if snap.LinkState == media.LinkStateFast || !snap.HasFeedback {
		return snap, false
	}
	if snap.LinkState == media.LinkStateCongested || snap.EstimatedKbps < wirePacerMaxActiveKbps {
		return snap, true
	}
	return snap, false
}

func (p *wireDrainPacer) recordSent(packetBytes int, adaptive *sessionAdaptive) {
	if packetBytes <= 0 {
		return
	}
	snap, active := shouldPaceWire(adaptive)
	if !active {
		p.drainUntil = time.Time{}
		return
	}
	estKbps := max(snap.EstimatedKbps, idlePNGMinEstimateKbps)
	now := p.nowTime()
	txDur := time.Duration(float64(packetBytes*8) / float64(estKbps) * float64(time.Millisecond))
	start := now
	if p.drainUntil.After(start) {
		start = p.drainUntil
	}
	next := start.Add(txDur)
	if maxUntil := now.Add(wirePacerMaxTrackedBacklog); next.After(maxUntil) {
		next = maxUntil
	}
	p.drainUntil = next
}

func (p *wireDrainPacer) waitAndCoalesce(ctx context.Context, frames <-chan chrome.CapturedFrame, captured chrome.CapturedFrame, adaptive *sessionAdaptive) (chrome.CapturedFrame, bool) {
	if frames == nil {
		return captured, true
	}
	if _, active := shouldPaceWire(adaptive); !active {
		return captured, true
	}
	backlog := p.drainUntil.Sub(p.nowTime())
	if backlog <= wirePacerTargetBacklog {
		return captured, true
	}
	waitDur := min(backlog-wirePacerTargetBacklog, wirePacerMaxWait)
	timer := time.NewTimer(waitDur)
	defer timer.Stop()

	latest := captured
	for {
		select {
		case <-ctx.Done():
			return chrome.CapturedFrame{}, false
		case <-timer.C:
			return latest, true
		case newer, ok := <-frames:
			if !ok {
				return latest, true
			}
			latest = newer
		}
	}
}
