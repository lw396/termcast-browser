package serve

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/transport"
)

type stubVideoSession struct {
	mu      sync.Mutex
	sent    []transport.VideoPacket
	sentCh  chan struct{}
	dropped atomic.Uint64
}

func (s *stubVideoSession) SendVideo(_ context.Context, pkt transport.VideoPacket) error {
	s.mu.Lock()
	s.sent = append(s.sent, pkt)
	s.mu.Unlock()
	select {
	case s.sentCh <- struct{}{}:
	default:
	}
	return nil
}

func (s *stubVideoSession) RecvVideo(ctx context.Context) (transport.VideoPacket, error) {
	<-ctx.Done()
	return transport.VideoPacket{}, ctx.Err()
}

func (s *stubVideoSession) SendControl(context.Context, protocol.ControlMessage) error { return nil }

func (s *stubVideoSession) RecvControl(ctx context.Context) (protocol.ControlMessage, error) {
	<-ctx.Done()
	return protocol.ControlMessage{}, ctx.Err()
}

func (s *stubVideoSession) Close() error { return nil }

func (s *stubVideoSession) VideoSendStats() transport.VideoSendStats {
	return transport.VideoSendStats{QueueCapacity: 4, DroppedFrames: s.dropped.Load()}
}

func (s *stubVideoSession) sentCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sent)
}

func TestPumpCapturedFramesSkipsKeyFrameReencodeForRawEncoder(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	sess := &stubVideoSession{sentCh: make(chan struct{}, 4)}
	frames := make(chan chrome.CapturedFrame)
	keyReqs := make(chan struct{})

	done := make(chan error, 1)
	go func() {
		done <- pumpCapturedFrames(ctx, framePump{
			sess:             sess,
			frames:           frames,
			enc:              media.NewRawEncoder(),
			keyFrameRequests: keyReqs,
		})
	}()

	frames <- chrome.CapturedFrame{Width: 2, Height: 2, Data: make([]byte, 16), Timestamp: time.Millisecond}
	<-sess.sentCh

	sess.dropped.Add(1)
	keyReqs <- struct{}{}
	close(frames)

	if err := <-done; err != nil {
		t.Fatalf("pumpCapturedFrames() error = %v", err)
	}
	if got := sess.sentCount(); got != 1 {
		t.Fatalf("raw encoder sent %d frames, want 1 (no redundant keyframe re-encode)", got)
	}
}
