package media

type EncoderConfig struct {
	Codec       Codec
	Width       int
	Height      int
	FPS         int
	BitrateKbps int
}

type Encoder interface {
	Encode(frame *Frame) (*EncodedPacket, error)
	Reconfigure(width, height int) error
	Close() error
}
