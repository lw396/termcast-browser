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
