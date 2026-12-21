package serve

import (
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
)

type tilePump struct {
	enc *media.TileDiffEncoder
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
	return &tilePump{
		enc: media.NewTileDiffEncoder(media.DefaultTileDiffConfig()),
	}
}

func (p *tilePump) onPNGAnchor(pngData []byte) {
	if p == nil || len(pngData) == 0 {
		return
	}
	if err := p.enc.SetAnchorPNG(pngData); err != nil {
		p.enc.Invalidate()
	}
}

func (p *tilePump) invalidate() {
	if p == nil {
		return
	}
	p.enc.Invalidate()
}

func (p *tilePump) tryEncodeFrame(captured chrome.CapturedFrame) tilePumpDecision {
	if p == nil || !p.enc.HasAnchor() {
		return tilePumpDecision{}
	}
	encodeStart := time.Now()
	res, err := p.enc.Encode(&media.Frame{
		Width:     captured.Width,
		Height:    captured.Height,
		Stride:    captured.Width * 4,
		Format:    media.PixelFormatRGBA,
		Data:      captured.Data,
		Timestamp: captured.Timestamp,
	})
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
