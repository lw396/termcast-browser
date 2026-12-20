package transport

import (
	"context"
	"time"

	"github.com/lw396/termcast-browser/internal/protocol"
)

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

type VideoDropNotifier interface {
	VideoDrops() <-chan struct{}
}

type VideoSendStats struct {
	QueuedFrames  int
	QueueCapacity int
	DroppedFrames uint64
}

type VideoSendStatsProvider interface {
	VideoSendStats() VideoSendStats
}
