package media

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/png"
	"sync/atomic"
)

type PNGDecoder struct {
	closed atomic.Bool
}

func NewPNGDecoder() *PNGDecoder {
	return &PNGDecoder{}
}

func (d *PNGDecoder) Decode(pkt *EncodedPacket) (*Frame, error) {
	if d.closed.Load() {
		return nil, errDecoderClosed
	}
	if pkt == nil || len(pkt.Data) == 0 {
		return nil, errors.New("media: empty encoded packet")
	}
	if pkt.Codec != "" && pkt.Codec != CodecPNG {
		return nil, fmt.Errorf("media: png decoder got codec %q", pkt.Codec)
	}

	cfg, err := png.DecodeConfig(bytes.NewReader(pkt.Data))
	if err != nil {
		return nil, fmt.Errorf("media: decode png header: %w", err)
	}
	if _, err := rawPixelByteCount(cfg.Width, cfg.Height); err != nil {
		return nil, err
	}

	img, err := png.Decode(bytes.NewReader(pkt.Data))
	if err != nil {
		return nil, fmt.Errorf("media: decode png frame: %w", err)
	}
	rgba := imageToPackedRGBA(img)
	bounds := rgba.Bounds()
	return &Frame{
		Width:     bounds.Dx(),
		Height:    bounds.Dy(),
		Stride:    bounds.Dx() * 4,
		Format:    PixelFormatRGBA,
		Data:      rgba.Pix,
		Timestamp: pkt.Timestamp,
	}, nil
}

func (d *PNGDecoder) Close() error {
	d.closed.Store(true)
	return nil
}

func imageToPackedRGBA(src image.Image) *image.RGBA {
	if rgba, ok := src.(*image.RGBA); ok && rgba.Stride == rgba.Bounds().Dx()*4 {
		return rgba
	}
	bounds := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, bounds.Dx(), bounds.Dy()))
	draw.Draw(dst, dst.Bounds(), src, bounds.Min, draw.Src)
	return dst
}

type MixedDecoder struct {
	primary Decoder
	pngDec  *PNGDecoder
	tileDec *TileDiffDecoder
	closed  atomic.Bool
}

func NewMixedDecoder(primary Decoder) *MixedDecoder {
	return &MixedDecoder{
		primary: primary,
		pngDec:  NewPNGDecoder(),
	}
}

func NewMixedDecoderWithTileDiff(primary Decoder) *MixedDecoder {
	return &MixedDecoder{
		primary: primary,
		pngDec:  NewPNGDecoder(),
		tileDec: NewTileDiffDecoder(),
	}
}

func (d *MixedDecoder) Decode(pkt *EncodedPacket) (*Frame, error) {
	if d.closed.Load() {
		return nil, errDecoderClosed
	}
	if pkt == nil || len(pkt.Data) == 0 {
		return nil, errors.New("media: empty encoded packet")
	}
	switch pkt.Codec {
	case CodecPNG:
		frame, err := d.pngDec.Decode(pkt)
		if err != nil {
			return nil, err
		}
		if d.tileDec != nil {
			if err := d.tileDec.SetAnchor(frame); err != nil {
				d.tileDec.Invalidate()
			}
		}
		return frame, nil
	case CodecTile:
		if d.tileDec == nil {
			return nil, errors.New("media: tile diff decoder not enabled")
		}
		return d.tileDec.Decode(pkt)
	default:
		if d.primary == nil {
			return nil, fmt.Errorf("media: no primary decoder for codec %q", pkt.Codec)
		}
		if d.tileDec != nil {
			d.tileDec.Invalidate()
		}
		return d.primary.Decode(pkt)
	}
}

func (d *MixedDecoder) Close() error {
	if !d.closed.CompareAndSwap(false, true) {
		return nil
	}
	var errs []error
	if err := d.pngDec.Close(); err != nil {
		errs = append(errs, err)
	}
	if d.tileDec != nil {
		if err := d.tileDec.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if d.primary != nil {
		if err := d.primary.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
