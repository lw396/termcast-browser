package media

import "time"

type PixelFormat string

const (
	PixelFormatRGBA PixelFormat = "rgba"
	PixelFormatBGRA PixelFormat = "bgra"
	PixelFormatI420 PixelFormat = "i420"
)

type Codec string

const (
	CodecH264 Codec = "h264"
	CodecVP8  Codec = "vp8"
)

type Frame struct {
	Width     int
	Height    int
	Stride    int
	Format    PixelFormat
	Data      []byte
	Timestamp time.Duration
}

type EncodedPacket struct {
	Codec     Codec
	Data      []byte
	Timestamp time.Duration
	KeyFrame  bool
}
