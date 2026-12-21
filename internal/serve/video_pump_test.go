package serve

import (
	"bytes"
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

type countingLossyEncoder struct {
	encodeCalls  atomic.Int32
	keyFrameReqs atomic.Int32
	forceKey     atomic.Bool
}

func (e *countingLossyEncoder) Encode(frame *media.Frame) (*media.EncodedPacket, error) {
	e.encodeCalls.Add(1)
	return &media.EncodedPacket{
		Codec:     media.CodecH264,
		Data:      []byte("h264-frame"),
		Timestamp: frame.Timestamp,
		KeyFrame:  e.forceKey.Swap(false),
	}, nil
}

func (e *countingLossyEncoder) RequestKeyFrame() {
	e.keyFrameReqs.Add(1)
	e.forceKey.Store(true)
}

func (e *countingLossyEncoder) Close() error { return nil }

func TestPumpCapturedFramesForwardsPNGDirectlyBypassingLossyEncoder(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	sess := &stubVideoSession{sentCh: make(chan struct{}, 8)}
	enc := &countingLossyEncoder{}
	frames := make(chan chrome.CapturedFrame)
	keyReqs := make(chan struct{})

	done := make(chan error, 1)
	go func() {
		done <- pumpCapturedFrames(ctx, framePump{
			sess:             sess,
			frames:           frames,
			enc:              enc,
			keyFrameRequests: keyReqs,
		})
	}()

	// 1. Motion frame encodes through the lossy video encoder.
	frames <- chrome.CapturedFrame{Width: 4, Height: 4, Data: make([]byte, 64), Timestamp: 10 * time.Millisecond}
	<-sess.sentCh
	if got := enc.encodeCalls.Load(); got != 1 {
		t.Fatalf("encodeCalls after motion frame = %d, want 1", got)
	}

	// 2. Idle lossless PNG frame bypasses the lossy video encoder completely.
	pngPayload := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 1, 2, 3}
	frames <- chrome.CapturedFrame{Width: 4, Height: 4, PNG: pngPayload, Timestamp: 20 * time.Millisecond}
	<-sess.sentCh
	if got := enc.encodeCalls.Load(); got != 1 {
		t.Fatalf("PNG frame called lossy encoder (encodeCalls=%d), want 1", got)
	}

	// 3. Keyframe request while idle on PNG still arms encoder for next motion frame and resends PNG directly.
	keyReqs <- struct{}{}
	<-sess.sentCh
	if got := enc.encodeCalls.Load(); got != 1 {
		t.Fatalf("keyframe request on PNG called lossy encoder (encodeCalls=%d), want 1", got)
	}
	if got := enc.keyFrameReqs.Load(); got != 1 {
		t.Fatalf("keyFrameReqs = %d, want 1 so next motion frame starts with keyframe", got)
	}

	// 4. Next motion frame goes through lossy encoder and emits a keyframe.
	frames <- chrome.CapturedFrame{Width: 4, Height: 4, Data: make([]byte, 64), Timestamp: 30 * time.Millisecond}
	<-sess.sentCh
	close(frames)

	if err := <-done; err != nil {
		t.Fatalf("pumpCapturedFrames() error = %v", err)
	}
	if got := enc.encodeCalls.Load(); got != 2 {
		t.Fatalf("final encodeCalls = %d, want 2", got)
	}

	sess.mu.Lock()
	sent := append([]transport.VideoPacket(nil), sess.sent...)
	sess.mu.Unlock()
	if len(sent) != 4 {
		t.Fatalf("sent %d packets, want 4", len(sent))
	}
	if sent[0].Codec != string(media.CodecH264) {
		t.Fatalf("pkt[0].Codec = %q, want h264", sent[0].Codec)
	}
	if sent[1].Codec != string(media.CodecPNG) || !sent[1].KeyFrame || !bytes.Equal(sent[1].Data, pngPayload) {
		t.Fatalf("pkt[1] = {Codec:%q KeyFrame:%v len:%d}, want png payload", sent[1].Codec, sent[1].KeyFrame, len(sent[1].Data))
	}
	if sent[2].Codec != string(media.CodecPNG) || !bytes.Equal(sent[2].Data, pngPayload) {
		t.Fatalf("pkt[2] after keyframe req = {Codec:%q len:%d}, want resent png payload", sent[2].Codec, len(sent[2].Data))
	}
	if sent[3].Codec != string(media.CodecH264) || !sent[3].KeyFrame {
		t.Fatalf("pkt[3] resumed motion = {Codec:%q KeyFrame:%v}, want h264 keyframe", sent[3].Codec, sent[3].KeyFrame)
	}
}
