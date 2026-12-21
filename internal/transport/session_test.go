package transport_test

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/transport"
)

func TestSessionRawFramesOverwriteOldestWithoutInterFrameGating(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	c1, c2 := net.Pipe()
	sender := transport.NewStreamSession(c1)
	receiver := transport.NewStreamSession(c2)
	t.Cleanup(func() {
		_ = sender.Close()
		_ = receiver.Close()
	})

	// Send more raw frames than the queue holds while receiver is not reading;
	// raw frames must stay deliverable without waiting for a keyframe flag.
	for i := range 24 {
		pkt := transport.VideoPacket{
			Codec:    "raw",
			Data:     []byte{byte(i)},
			KeyFrame: false,
		}
		if err := sender.SendVideo(ctx, pkt); err != nil {
			t.Fatalf("SendVideo(raw %d) error = %v", i, err)
		}
	}

	got, err := receiver.RecvVideo(ctx)
	if err != nil {
		t.Fatalf("RecvVideo() error = %v", err)
	}
	if got.Codec != "raw" || len(got.Data) != 1 {
		t.Fatalf("RecvVideo() = %+v, want raw packet", got)
	}
}
