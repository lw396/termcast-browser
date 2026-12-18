package rtc

import (
	"context"
	"time"

	"github.com/lw396/termcast-browser/internal/protocol"
)

type VideoSample struct {
	Data     []byte
	Duration time.Duration
}

type Session interface {
	WriteVideo(ctx context.Context, sample VideoSample) error
	ReadVideo(ctx context.Context) (VideoSample, error)
	SendControl(ctx context.Context, msg protocol.ControlMessage) error
	Controls() <-chan protocol.ControlMessage
	Close() error
}
