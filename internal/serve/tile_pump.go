package serve

import (
	"context"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/transport"
)

const (
	smallMotionAnchorStreak = 3
	anchorRequestCooldown   = 1500 * time.Millisecond
)

type tilePump struct {
	enc           *media.TileDiffEncoder
	cfg           media.TileDiffConfig
	now           func() time.Time
	prevProbe     *media.Frame
	smallStreak   int
	lastAnchorReq time.Time
}

type tilePumpDecision struct {
	handled      bool
	packet       *media.EncodedPacket
	encodeDur    time.Duration
	needVideoKey bool
}

func newTilePump(enabled bool) *tilePump {
	if !enabled {
		return nil
	}
	cfg := media.DefaultTileDiffConfig()
	return &tilePump{
		enc: media.NewTileDiffEncoder(cfg),
		cfg: cfg,
		now: time.Now,
	}
}

func (p *tilePump) onPNGAnchor(pngData []byte) {
	if p == nil || len(pngData) == 0 {
		return
	}
	p.prevProbe = nil
	p.smallStreak = 0
	if err := p.enc.SetAnchorPNG(pngData); err != nil {
		p.enc.Invalidate()
	}
}

func (p *tilePump) hasAnchor() bool {
	return p != nil && p.enc.HasAnchor()
}

func (p *tilePump) invalidate() {
	if p == nil {
		return
	}
	p.prevProbe = nil
	p.smallStreak = 0
	p.enc.Invalidate()
}

func (p *tilePump) shouldRequestAnchor(captured chrome.CapturedFrame) bool {
	if p == nil || p.enc.HasAnchor() || len(captured.Data) == 0 {
		return false
	}
	cur := &media.Frame{
		Width:  captured.Width,
		Height: captured.Height,
		Stride: captured.Width * 4,
		Format: media.PixelFormatRGBA,
		Data:   captured.Data,
	}
	prev := p.prevProbe
	p.prevProbe = cur
	if prev == nil || prev.Width != cur.Width || prev.Height != cur.Height {
		p.smallStreak = 0
		return false
	}
	dirty, ok := media.TileDiffWithinThreshold(prev, cur, p.cfg)
	if !ok {
		p.smallStreak = 0
		return false
	}
	if dirty == 0 {
		return false
	}
	p.smallStreak++
	if p.smallStreak < smallMotionAnchorStreak {
		return false
	}
	now := p.now()
	if !p.lastAnchorReq.IsZero() && now.Sub(p.lastAnchorReq) < anchorRequestCooldown {
		return false
	}
	p.smallStreak = 0
	p.lastAnchorReq = now
	return true
}

func (p *tilePump) tryEncodeFrame(captured chrome.CapturedFrame) tilePumpDecision {
	if p == nil || !p.enc.HasAnchor() {
		return tilePumpDecision{}
	}
	tol := p.cfg.ChannelTolerance
	if captured.SourceFormat == chrome.ScreencastFormatPNG {
		tol = 0
	}
	encodeStart := time.Now()
	res, err := p.enc.EncodeWithTolerance(&media.Frame{
		Width:     captured.Width,
		Height:    captured.Height,
		Stride:    captured.Width * 4,
		Format:    media.PixelFormatRGBA,
		Data:      captured.Data,
		Timestamp: captured.Timestamp,
	}, tol)
	encodeDur := time.Since(encodeStart)
	if err != nil {
		p.enc.Invalidate()
		return tilePumpDecision{needVideoKey: true}
	}
	switch res.Outcome {
	case media.TileDiffUnchanged:
		return tilePumpDecision{handled: true}
	case media.TileDiffEncoded:
		return tilePumpDecision{handled: true, packet: res.Packet, encodeDur: encodeDur}
	default:
		return tilePumpDecision{needVideoKey: true}
	}
}

func sendTilePacket(ctx context.Context, sess transport.Session, decision tilePumpDecision) (frameSendOutcome, error) {
	sendDur, err := sendEncodedPacket(ctx, sess, decision.packet)
	if err != nil {
		return frameSendOutcome{}, err
	}
	return frameSendOutcome{
		codec:     string(decision.packet.Codec),
		bytes:     len(decision.packet.Data),
		encodeDur: decision.encodeDur,
		hasEncode: true,
		sendDur:   sendDur,
		sent:      true,
	}, nil
}
