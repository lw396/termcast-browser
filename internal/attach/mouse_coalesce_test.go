package attach

import (
	"context"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/transport"
)

func makeMoveMsg(x, y float64) protocol.ControlMessage {
	return protocol.ControlMessage{
		Type: protocol.MessageTypeMouse,
		Mouse: &protocol.MouseEvent{
			Action: protocol.MouseMove,
			Button: protocol.MouseButtonLeft,
			X:      x,
			Y:      y,
		},
	}
}

func TestMouseMoveCoalescerImmediateFirstAndCoalescesBurst(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c := newMouseMoveCoalescer(16*time.Millisecond, func() time.Time { return now })
	defer c.close()

	// First move sends immediately with zero delay.
	got, ok := c.submitMove(makeMoveMsg(10, 20))
	if !ok || got.Mouse.X != 10 || got.Mouse.Y != 20 {
		t.Fatalf("first submitMove() = (%+v, %v), want (10,20, true)", got, ok)
	}

	// Rapid moves inside 16ms window are coalesced to the latest coordinates.
	now = now.Add(4 * time.Millisecond)
	if _, ok := c.submitMove(makeMoveMsg(30, 40)); ok {
		t.Fatal("move at +4ms sent immediately, want coalesced")
	}
	if c.timerCh() == nil {
		t.Fatal("expected flush timer to be armed")
	}

	now = now.Add(4 * time.Millisecond)
	if _, ok := c.submitMove(makeMoveMsg(50, 60)); ok {
		t.Fatal("move at +8ms sent immediately, want coalesced")
	}

	// Flush returns only the latest pending coordinate (50, 60) and clears timer.
	now = now.Add(8 * time.Millisecond)
	flushed, ok := c.flush()
	if !ok || flushed.Mouse.X != 50 || flushed.Mouse.Y != 60 {
		t.Fatalf("flush() = (%+v, %v), want (50,60, true)", flushed, ok)
	}
	if c.timerCh() != nil {
		t.Fatal("expected flush timer to be disarmed after flush")
	}
	if _, ok := c.flush(); ok {
		t.Fatal("second flush() = true, want false")
	}

	// After the interval elapses, next move sends immediately again.
	now = now.Add(20 * time.Millisecond)
	got2, ok := c.submitMove(makeMoveMsg(90, 100))
	if !ok || got2.Mouse.X != 90 || got2.Mouse.Y != 100 {
		t.Fatalf("post-interval submitMove() = (%+v, %v), want (90,100, true)", got2, ok)
	}
}

func makeWheelMsg(x, y, dy float64) protocol.ControlMessage {
	return protocol.ControlMessage{
		Type: protocol.MessageTypeMouse,
		Mouse: &protocol.MouseEvent{
			Action: protocol.MouseWheel,
			X:      x,
			Y:      y,
			DeltaY: dy,
		},
	}
}

func TestMouseCoalescerSumsWheelDeltasAndFlushesAcrossActionSwitch(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c := newMouseMoveCoalescer(16*time.Millisecond, func() time.Time { return now })
	defer c.close()

	got, ok := c.submitMouse(makeWheelMsg(100, 200, 40))
	if !ok || got.Mouse.DeltaY != 40 {
		t.Fatalf("first wheel = (%+v, %v), want DeltaY=40", got, ok)
	}

	now = now.Add(4 * time.Millisecond)
	if _, ok := c.submitMouse(makeWheelMsg(102, 204, 50)); ok {
		t.Fatal("second wheel inside 16ms sent immediately, want coalesced")
	}
	now = now.Add(4 * time.Millisecond)
	if _, ok := c.submitMouse(makeWheelMsg(105, 208, 60)); ok {
		t.Fatal("third wheel inside 16ms sent immediately, want coalesced")
	}

	// Switching to MouseMove flushes the summed wheel (DeltaY=110) before queuing the move.
	now = now.Add(4 * time.Millisecond)
	flushed, ok := c.submitMouse(makeMoveMsg(300, 400))
	if !ok || flushed.Mouse.Action != protocol.MouseWheel || flushed.Mouse.DeltaY != 110 || flushed.Mouse.X != 105 {
		t.Fatalf("action switch flush = (%+v, %v), want wheel DeltaY=110 X=105", flushed, ok)
	}
	moveMsg, ok := c.flush()
	if !ok || moveMsg.Mouse.Action != protocol.MouseMove || moveMsg.Mouse.X != 300 {
		t.Fatalf("pending move flush = (%+v, %v), want move X=300", moveMsg, ok)
	}
}

type stubPendingSession struct {
	pending int
}

func (s *stubPendingSession) SendVideo(context.Context, transport.VideoPacket) error { return nil }
func (s *stubPendingSession) RecvVideo(context.Context) (transport.VideoPacket, error) {
	return transport.VideoPacket{}, nil
}
func (s *stubPendingSession) SendControl(context.Context, protocol.ControlMessage) error { return nil }
func (s *stubPendingSession) RecvControl(context.Context) (protocol.ControlMessage, error) {
	return protocol.ControlMessage{}, nil
}
func (s *stubPendingSession) Close() error            { return nil }
func (s *stubPendingSession) PendingVideoFrames() int { return s.pending }

func TestShouldSkipStaleRender(t *testing.T) {
	sess := &stubPendingSession{pending: 2}
	rt := &viewerRuntime{sess: sess}

	// Never skip the very first frame.
	if rt.shouldSkipStaleRender(time.Time{}) {
		t.Fatal("shouldSkipStaleRender(zero) = true, want false")
	}
	// Skip when newer decoded packets are queued and we rendered recently.
	if !rt.shouldSkipStaleRender(time.Now().Add(-20 * time.Millisecond)) {
		t.Fatal("shouldSkipStaleRender(recent, pending=2) = false, want true")
	}
	// Never skip longer than maxSkipRenderWindow.
	if rt.shouldSkipStaleRender(time.Now().Add(-maxSkipRenderWindow - 10*time.Millisecond)) {
		t.Fatal("shouldSkipStaleRender(stale window) = true, want false")
	}
	// Never skip when caught up (pending == 0).
	sess.pending = 0
	if rt.shouldSkipStaleRender(time.Now().Add(-10 * time.Millisecond)) {
		t.Fatal("shouldSkipStaleRender(pending=0) = true, want false")
	}
}

