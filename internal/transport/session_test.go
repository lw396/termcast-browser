package transport

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
)

func TestEnqueueLatestVideoDropsOldestAndTracksCount(t *testing.T) {
	ch := make(chan VideoPacket, 2)
	done := make(chan struct{})
	var dropped atomic.Uint64
	var dropCallbacks atomic.Int32

	target := videoEnqueueTarget{
		ch:          ch,
		done:        done,
		errFn:       func() error { return ErrSessionClosed },
		dropCounter: &dropped,
		onDrop: func() {
			dropCallbacks.Add(1)
		},
	}

	for i := range 4 {
		pkt := VideoPacket{Codec: "h264", Data: []byte{byte(i)}}
		if err := enqueueLatestVideo(t.Context(), target, pkt); err != nil {
			t.Fatalf("enqueueLatestVideo(%d) error = %v", i, err)
		}
	}

	if got := dropped.Load(); got != 2 {
		t.Fatalf("dropped = %d, want 2", got)
	}
	if got := dropCallbacks.Load(); got < 2 {
		t.Fatalf("dropCallbacks = %d, want >= 2", got)
	}

	first := <-ch
	second := <-ch
	if first.Data[0] != 2 || second.Data[0] != 3 {
		t.Fatalf("queued packets = [%d, %d], want [2, 3]", first.Data[0], second.Data[0])
	}

	close(done)
	if err := enqueueLatestVideo(t.Context(), target, VideoPacket{}); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("enqueueLatestVideo(closed) error = %v, want ErrSessionClosed", err)
	}
}

func TestRecvFromChanDrainsBufferedBeforeReturningCloseErr(t *testing.T) {
	ch := make(chan int, 2)
	done := make(chan struct{})
	sentinel := errors.New("boom")

	ch <- 10
	ch <- 20
	close(done)

	got1, err := recvFromChan(t.Context(), done, ch, func() error { return sentinel })
	if err != nil || got1 != 10 {
		t.Fatalf("first recv = (%d, %v), want (10, nil)", got1, err)
	}
	got2, err := recvFromChan(t.Context(), done, ch, func() error { return sentinel })
	if err != nil || got2 != 20 {
		t.Fatalf("second recv = (%d, %v), want (20, nil)", got2, err)
	}
	if _, err := recvFromChan(t.Context(), done, ch, func() error { return sentinel }); !errors.Is(err, sentinel) {
		t.Fatalf("third recv error = %v, want %v", err, sentinel)
	}

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	openDone := make(chan struct{})
	if _, err := recvFromChan(canceledCtx, openDone, ch, func() error { return sentinel }); !errors.Is(err, context.Canceled) {
		t.Fatalf("recvFromChan(canceled) error = %v, want context.Canceled", err)
	}
}

func TestSessionErrStateAndVideoSendStats(t *testing.T) {
	var state sessionErrState
	if !errors.Is(state.get(), ErrSessionClosed) {
		t.Fatalf("default sessionErrState.get() = %v, want ErrSessionClosed", state.get())
	}

	first := errors.New("first error")
	second := errors.New("second error")
	state.record(first)
	state.record(second)
	if !errors.Is(state.get(), first) {
		t.Fatalf("sessionErrState.get() = %v, want %v", state.get(), first)
	}

	stats := VideoSendStats{QueuedFrames: 1, QueueCapacity: 4, DroppedFrames: 7}
	if stats.QueuedFrames != 1 || stats.QueueCapacity != 4 || stats.DroppedFrames != 7 {
		t.Fatalf("unexpected VideoSendStats = %+v", stats)
	}
}

func TestGOPVideoGateProtectsInterFrameAndAllowsRawOverwrite(t *testing.T) {
	ch := make(chan VideoPacket, 2)
	done := make(chan struct{})
	var drops atomic.Uint64
	var dropCallbacks int
	target := videoEnqueueTarget{
		ch:          ch,
		done:        done,
		dropCounter: &drops,
		onDrop:      func() { dropCallbacks++ },
	}

	var gate gopVideoGate
	// Fill queue with KeyFrame #0 + P-frame #1.
	_ = gate.enqueue(t.Context(), target, VideoPacket{Codec: "h264", Data: []byte("k0"), KeyFrame: true})
	_ = gate.enqueue(t.Context(), target, VideoPacket{Codec: "h264", Data: []byte("p1")})
	// Overflow with P-frame #2 -> must drop #2 (preserving k0, p1) and mark GOP broken.
	_ = gate.enqueue(t.Context(), target, VideoPacket{Codec: "h264", Data: []byte("p2")})
	if got := string((<-ch).Data); got != "k0" {
		t.Fatalf("first pkt = %q, want k0", got)
	}
	if got := string((<-ch).Data); got != "p1" {
		t.Fatalf("second pkt = %q, want p1", got)
	}
	// Even with empty queue, subsequent P-frame #3 must be dropped until a KeyFrame arrives.
	_ = gate.enqueue(t.Context(), target, VideoPacket{Codec: "h264", Data: []byte("p3")})
	if len(ch) != 0 {
		t.Fatalf("orphaned P-frame p3 was enqueued while awaiting keyframe")
	}
	if dropCallbacks < 2 || drops.Load() < 2 {
		t.Fatalf("drops=%d callbacks=%d, want >=2", drops.Load(), dropCallbacks)
	}
	// Next KeyFrame resets the gate cleanly.
	_ = gate.enqueue(t.Context(), target, VideoPacket{Codec: "h264", Data: []byte("k4"), KeyFrame: true})
	if got := string((<-ch).Data); got != "k4" {
		t.Fatalf("recovery keyframe = %q, want k4", got)
	}
	// Raw frames still overwrite oldest freely without gating.
	for _, id := range []string{"r1", "r2", "r3"} {
		_ = gate.enqueue(t.Context(), target, VideoPacket{Codec: "raw", Data: []byte(id)})
	}
	if got := string((<-ch).Data); got != "r2" {
		t.Fatalf("raw pkt 1 = %q, want r2", got)
	}
	if got := string((<-ch).Data); got != "r3" {
		t.Fatalf("raw pkt 2 = %q, want r3", got)
	}
}
