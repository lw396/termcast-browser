package serve

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/transport"
)

func TestControlDispatchQueueCoalescesWheelAndMovePreservingOrder(t *testing.T) {
	q := newControlDispatchQueue()

	// Coalesce consecutive wheel ticks by summing DeltaX/DeltaY.
	for i := range 5 {
		q.push(protocol.ControlMessage{
			Type: protocol.MessageTypeMouse,
			Mouse: &protocol.MouseEvent{
				Action: protocol.MouseWheel,
				X:      float64(100 + i),
				Y:      float64(200 + i),
				DeltaY: 40,
			},
		})
	}
	// Click breaks coalescing boundary.
	q.push(protocol.ControlMessage{
		Type:  protocol.MessageTypeMouse,
		Mouse: &protocol.MouseEvent{Action: protocol.MouseDown, Button: protocol.MouseButtonLeft, X: 104, Y: 204},
	})
	// Consecutive moves coalesce to latest coords.
	q.push(protocol.ControlMessage{
		Type:  protocol.MessageTypeMouse,
		Mouse: &protocol.MouseEvent{Action: protocol.MouseMove, X: 110, Y: 210},
	})
	q.push(protocol.ControlMessage{
		Type:  protocol.MessageTypeMouse,
		Mouse: &protocol.MouseEvent{Action: protocol.MouseMove, X: 150, Y: 250},
	})
	q.close()

	ctx := t.Context()
	m1, ok := q.pop(ctx)
	if !ok || m1.Mouse == nil || m1.Mouse.Action != protocol.MouseWheel || m1.Mouse.DeltaY != 200 || m1.Mouse.X != 104 {
		t.Fatalf("pop(1) = (%+v, %v), want coalesced wheel DeltaY=200 X=104", m1, ok)
	}
	m2, ok := q.pop(ctx)
	if !ok || m2.Mouse == nil || m2.Mouse.Action != protocol.MouseDown {
		t.Fatalf("pop(2) = (%+v, %v), want MouseDown", m2, ok)
	}
	m3, ok := q.pop(ctx)
	if !ok || m3.Mouse == nil || m3.Mouse.Action != protocol.MouseMove || m3.Mouse.X != 150 || m3.Mouse.Y != 250 {
		t.Fatalf("pop(3) = (%+v, %v), want latest MouseMove (150,250)", m3, ok)
	}
	if _, ok := q.pop(ctx); ok {
		t.Fatal("expected empty closed queue")
	}
}

type fakeControlSession struct {
	ctrlIn chan protocol.ControlMessage
	done   chan struct{}
}

func (s *fakeControlSession) SendVideo(context.Context, transport.VideoPacket) error { return nil }
func (s *fakeControlSession) RecvVideo(ctx context.Context) (transport.VideoPacket, error) {
	<-ctx.Done()
	return transport.VideoPacket{}, ctx.Err()
}
func (s *fakeControlSession) SendControl(context.Context, protocol.ControlMessage) error { return nil }
func (s *fakeControlSession) RecvControl(ctx context.Context) (protocol.ControlMessage, error) {
	select {
	case msg, ok := <-s.ctrlIn:
		if !ok {
			return protocol.ControlMessage{}, transport.ErrSessionClosed
		}
		return msg, nil
	case <-ctx.Done():
		return protocol.ControlMessage{}, ctx.Err()
	}
}
func (s *fakeControlSession) Close() error { return nil }

func TestPumpControlMessagesProcessesNetworkFeedbackImmediatelyBehindSlowWheelEvents(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	adaptive := newSessionAdaptive(adaptiveSpec{
		codec:  media.CodecH264,
		width:  3552,
		height: 1762,
	})
	sess := &fakeControlSession{
		ctrlIn: make(chan protocol.ControlMessage, 64),
		done:   make(chan struct{}),
	}

	// Simulate slow Chrome CDP DispatchMouse taking 180ms per call, while 20 wheel events
	// arrive ahead of a NetworkFeedback message.
	var (
		mu          sync.Mutex
		wheelCalls  int
		totalDeltaY float64
	)
	slowDispatch := func(_ context.Context, msg protocol.ControlMessage) error {
		if msg.Type == protocol.MessageTypeMouse && msg.Mouse != nil && msg.Mouse.Action == protocol.MouseWheel {
			time.Sleep(180 * time.Millisecond)
			mu.Lock()
			wheelCalls++
			totalDeltaY += msg.Mouse.DeltaY
			mu.Unlock()
		}
		return nil
	}

	feedbackCh := make(chan media.BWESnapshot, 1)
	adaptive.addSnapshotListener(func(snap media.BWESnapshot) {
		select {
		case feedbackCh <- snap:
		default:
		}
	})

	d := &Daemon{}
	pumpDone := make(chan error, 1)
	go func() {
		pumpDone <- d.pumpControlMessages(ctx, sess, controlHandler{
			adaptive:     adaptive,
			dispatchFunc: slowDispatch,
		})
	}()

	// Burst 20 wheel ticks followed immediately by NetworkFeedback with a fresh timestamp.
	for range 20 {
		sess.ctrlIn <- protocol.ControlMessage{
			Type:  protocol.MessageTypeMouse,
			Mouse: &protocol.MouseEvent{Action: protocol.MouseWheel, X: 300, Y: 300, DeltaY: 50},
		}
	}
	ts := adaptive.nextPacketTimestamp()
	sentAt := time.Now()
	sess.ctrlIn <- protocol.ControlMessage{
		Type: protocol.MessageTypeNetworkFeedback,
		NetworkFeedback: &protocol.NetworkFeedback{
			EchoTimestampNs: int64(ts),
			BytesReceived:   200_000,
			FramesReceived:  2,
			WindowMs:        100,
		},
	}

	select {
	case snap := <-feedbackCh:
		elapsed := time.Since(sentAt)
		if elapsed > 60*time.Millisecond {
			t.Fatalf("NetworkFeedback blocked behind slow wheel RPCs: elapsed=%v, want <= 60ms", elapsed)
		}
		if snap.RTTMs > 50 {
			t.Fatalf("NetworkFeedback RTTMs poisoned by wheel queue: %.1fms, want <= 50ms", snap.RTTMs)
		}
		if snap.LinkState != media.LinkStateFast {
			t.Fatalf("LinkState = %q, want fast", snap.LinkState)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for immediate NetworkFeedback behind slow wheel burst")
	}

	close(sess.ctrlIn)
	<-pumpDone

	mu.Lock()
	gotCalls, gotDelta := wheelCalls, totalDeltaY
	mu.Unlock()
	if gotDelta != 1000 {
		t.Fatalf("total coalesced DeltaY = %.0f, want 1000", gotDelta)
	}
	if gotCalls >= 10 {
		t.Fatalf("expected wheel events to coalesce dramatically under slow CDP, got %d calls for 20 events", gotCalls)
	}
}
