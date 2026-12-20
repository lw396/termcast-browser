package media

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync/atomic"
)

const (
	rawHeaderSize    = 12
	maxRawFrameBytes = 60 << 20
)

var (
	rawFrameMagic    = [4]byte{'T', 'C', 'B', 'R'}
	errDecoderClosed = errors.New("media: decoder closed")
)

func NewEncoder(cfg EncoderConfig) (Encoder, error) {
	if cfg.Codec == CodecRaw {
		return NewRawEncoder(), nil
	}
	return NewFFmpegEncoder(cfg)
}

func NewDecoder(cfg DecoderConfig) (Decoder, error) {
	if cfg.Codec == CodecRaw {
		return NewRawDecoder(), nil
	}
	return NewFFmpegDecoder(cfg)
}

type RawEncoder struct {
	closed atomic.Bool
}

func NewRawEncoder() *RawEncoder {
	return &RawEncoder{}
}

func (e *RawEncoder) Encode(frame *Frame) (*EncodedPacket, error) {
	if e.closed.Load() {
		return nil, errEncoderClosed
	}
	if frame == nil {
		return nil, errors.New("media: nil frame")
	}
	if frame.Format != PixelFormatRGBA {
		return nil, fmt.Errorf("media: unsupported pixel format %q (want rgba)", frame.Format)
	}
	pixelBytes, err := rawPixelByteCount(frame.Width, frame.Height)
	if err != nil {
		return nil, err
	}

	rowBytes := frame.Width * 4
	stride := cmp.Or(frame.Stride, rowBytes)
	if stride < rowBytes {
		return nil, fmt.Errorf("media: invalid frame stride %d (min %d)", stride, rowBytes)
	}
	if len(frame.Data) < stride*frame.Height {
		return nil, fmt.Errorf("media: frame buffer too short (%d bytes)", len(frame.Data))
	}

	buf := make([]byte, rawHeaderSize+pixelBytes)
	copy(buf[0:4], rawFrameMagic[:])
	binary.BigEndian.PutUint32(buf[4:8], uint32(frame.Width))
	binary.BigEndian.PutUint32(buf[8:12], uint32(frame.Height))
	copyPackedRGBA(buf[rawHeaderSize:], frame.Data, packedRGBACopy{
		widthBytes: rowBytes,
		height:     frame.Height,
		stride:     stride,
	})

	return &EncodedPacket{
		Codec:     CodecRaw,
		Data:      buf,
		Timestamp: frame.Timestamp,
		KeyFrame:  true,
	}, nil
}

func (e *RawEncoder) Close() error {
	e.closed.Store(true)
	return nil
}

type RawDecoder struct {
	closed atomic.Bool
}

func NewRawDecoder() *RawDecoder {
	return &RawDecoder{}
}

func (d *RawDecoder) Decode(pkt *EncodedPacket) (*Frame, error) {
	if d.closed.Load() {
		return nil, errDecoderClosed
	}
	if pkt == nil || len(pkt.Data) < rawHeaderSize {
		return nil, errors.New("media: invalid raw packet")
	}
	if pkt.Codec != "" && pkt.Codec != CodecRaw {
		return nil, fmt.Errorf("media: raw decoder got codec %q", pkt.Codec)
	}
	if !bytes.Equal(pkt.Data[0:4], rawFrameMagic[:]) {
		return nil, errors.New("media: invalid raw frame magic")
	}

	w := binary.BigEndian.Uint32(pkt.Data[4:8])
	h := binary.BigEndian.Uint32(pkt.Data[8:12])
	pixelBytes, err := rawPixelByteCountUint32(w, h)
	if err != nil {
		return nil, err
	}
	if len(pkt.Data) != rawHeaderSize+pixelBytes {
		return nil, fmt.Errorf("media: raw frame length %d != expected %d", len(pkt.Data), rawHeaderSize+pixelBytes)
	}

	return &Frame{
		Width:     int(w),
		Height:    int(h),
		Stride:    int(w) * 4,
		Format:    PixelFormatRGBA,
		Data:      bytes.Clone(pkt.Data[rawHeaderSize:]),
		Timestamp: pkt.Timestamp,
	}, nil
}

func (d *RawDecoder) Close() error {
	d.closed.Store(true)
	return nil
}

type packedRGBACopy struct {
	widthBytes int
	height     int
	stride     int
}

func copyPackedRGBA(dst, src []byte, dims packedRGBACopy) {
	if dims.stride == dims.widthBytes {
		copy(dst, src[:dims.widthBytes*dims.height])
		return
	}
	for y := range dims.height {
		srcOff := y * dims.stride
		dstOff := y * dims.widthBytes
		copy(dst[dstOff:dstOff+dims.widthBytes], src[srcOff:srcOff+dims.widthBytes])
	}
}

func rawPixelByteCount(width, height int) (int, error) {
	if width <= 0 || height <= 0 || width > math.MaxUint32 || height > math.MaxUint32 {
		return 0, fmt.Errorf("media: invalid raw frame dimensions %dx%d", width, height)
	}
	return rawPixelByteCountUint32(uint32(width), uint32(height))
}

func rawPixelByteCountUint32(width, height uint32) (int, error) {
	if width == 0 || height == 0 {
		return 0, fmt.Errorf("media: invalid raw frame dimensions %dx%d", width, height)
	}
	if uint64(width) > maxRawFrameBytes/4/uint64(height) {
		return 0, fmt.Errorf("media: raw frame dimensions %dx%d exceed %d byte limit", width, height, maxRawFrameBytes)
	}
	return int(width) * int(height) * 4, nil
}
