package media

type Decoder interface {
	Decode(pkt *EncodedPacket) (*Frame, error)
	Close() error
}
