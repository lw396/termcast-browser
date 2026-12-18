package transport

import (
	"context"
	"errors"
	"time"

	"github.com/lw396/termcast-browser/internal/protocol"
)

var ErrNotImplemented = errors.New("transport: not implemented")

type VideoPacket struct {
	Codec     string
	Data      []byte
	Timestamp time.Duration
	KeyFrame  bool
}

type Session interface {
	SendVideo(ctx context.Context, pkt VideoPacket) error
	RecvVideo(ctx context.Context) (VideoPacket, error)
	SendControl(ctx context.Context, msg protocol.ControlMessage) error
	RecvControl(ctx context.Context) (protocol.ControlMessage, error)
	Close() error
}
