package chrome

import (
	"context"
	"sync"
	"testing"
	"time"
)

func fixedInterval(d time.Duration) func(time.Time) time.Duration {
	return func(time.Time) time.Duration { return d }
}

func TestAckPacerImmediateFirstAndPacedSubsequent(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var (
		mu   sync.Mutex
		sent []screencastAck
		at   []time.Time
	)
	sentCh := make(chan screencastAck, 8)
	pacer := newAckPacer(ackPacerConfig{
		intervalFn: fixedInterval(40 * time.Millisecond),
		now:        time.Now,
		send: func(ack screencastAck) {
			mu.Lock()
			sent = append(sent, ack)
			at = append(at, time.Now())
			mu.Unlock()
			sentCh <- ack
		},
	})
	var wg sync.WaitGroup
	wg.Go(func() { pacer.run(ctx) })
	defer func() {
		cancel()
		wg.Wait()
	}()

	start := time.Now()
	pacer.enqueue(screencastAck{sessionID: "s1", frameID: 1})
	select {
	case got := <-sentCh:
		if got.frameID != 1 {
			t.Fatalf("first ack frameID = %d, want 1", got.frameID)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for immediate first ack")
	}
	if elapsed := time.Since(start); elapsed >= 30*time.Millisecond {
		t.Fatalf("first ack took %v, want immediate (<30ms)", elapsed)
	}

	pacer.enqueue(screencastAck{sessionID: "s1", frameID: 2})
	select {
	case got := <-sentCh:
		if got.frameID != 2 {
			t.Fatalf("second ack frameID = %d, want 2", got.frameID)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for paced second ack")
	}

	mu.Lock()
	gap := at[1].Sub(at[0])
	mu.Unlock()
	if gap < 30*time.Millisecond {
		t.Fatalf("paced ack gap = %v, want >= 30ms", gap)
	}
}

func TestAckPacerBurstEnqueuesFIFOAndPacesEveryFrame(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var (
		mu sync.Mutex
		at []time.Time
	)
	sentCh := make(chan screencastAck, 8)
	pacer := newAckPacer(ackPacerConfig{
		intervalFn: fixedInterval(35 * time.Millisecond),
		now:        time.Now,
		send: func(ack screencastAck) {
			mu.Lock()
			at = append(at, time.Now())
			mu.Unlock()
			sentCh <- ack
		},
	})
	var wg sync.WaitGroup
	wg.Go(func() { pacer.run(ctx) })
	defer func() {
		cancel()
		wg.Wait()
	}()

	pacer.enqueue(screencastAck{sessionID: "s1", frameID: 1})
	pacer.enqueue(screencastAck{sessionID: "s1", frameID: 2})
	pacer.enqueue(screencastAck{sessionID: "s1", frameID: 3})

	for want := int64(1); want <= 3; want++ {
		select {
		case got := <-sentCh:
			if got.frameID != want {
				t.Fatalf("ack frameID = %d, want %d", got.frameID, want)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatalf("timed out waiting for ack %d", want)
		}
	}

	mu.Lock()
	totalSpan := at[2].Sub(at[0])
	mu.Unlock()
	if totalSpan < 55*time.Millisecond {
		t.Fatalf("3-frame burst ack span = %v, want >= 55ms (no early flush)", totalSpan)
	}
}

func TestAckPacerResetRestoresImmediateAck(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	sentCh := make(chan screencastAck, 8)
	pacer := newAckPacer(ackPacerConfig{
		intervalFn: fixedInterval(200 * time.Millisecond),
		now:        time.Now,
		send: func(ack screencastAck) {
			sentCh <- ack
		},
	})
	var wg sync.WaitGroup
	wg.Go(func() { pacer.run(ctx) })
	defer func() {
		cancel()
		wg.Wait()
	}()

	pacer.enqueue(screencastAck{sessionID: "s1", frameID: 1})
	<-sentCh
	pacer.enqueue(screencastAck{sessionID: "s1", frameID: 2})
	pacer.reset()

	start := time.Now()
	pacer.enqueue(screencastAck{sessionID: "s2", frameID: 3})
	select {
	case got := <-sentCh:
		if got.sessionID != "s2" || got.frameID != 3 {
			t.Fatalf("post-reset ack = %+v, want {s2 3}", got)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for post-reset immediate ack")
	}
	if elapsed := time.Since(start); elapsed >= 50*time.Millisecond {
		t.Fatalf("post-reset ack took %v, want immediate (<50ms)", elapsed)
	}
}

func TestAckPacerDisabledWhenNonPositive(t *testing.T) {
	sentCh := make(chan screencastAck, 4)
	pacer := newAckPacer(ackPacerConfig{
		intervalFn: fixedInterval(-1),
		now:        time.Now,
		send: func(ack screencastAck) {
			sentCh <- ack
		},
	})
	pacer.enqueue(screencastAck{sessionID: "s1", frameID: 1})
	pacer.enqueue(screencastAck{sessionID: "s1", frameID: 2})
	if got := (<-sentCh).frameID; got != 1 {
		t.Fatalf("first ack = %d, want 1", got)
	}
	if got := (<-sentCh).frameID; got != 2 {
		t.Fatalf("second ack = %d, want 2", got)
	}
}

func TestEffectiveFrameIntervalBoostsDuringInteraction(t *testing.T) {
	client := NewClient("")
	runner := &captureRunner{
		client: client,
		opts:   CaptureOptions{MinFrameInterval: defaultMinFrameInterval},
	}

	now := time.Now()
	if got := runner.effectiveFrameInterval(now); got != defaultMinFrameInterval {
		t.Fatalf("baseline effectiveFrameInterval = %v, want %v", got, defaultMinFrameInterval)
	}

	client.noteInteraction()
	if got := runner.effectiveFrameInterval(time.Now()); got != defaultInteractiveFrameInterval {
		t.Fatalf("boosted effectiveFrameInterval = %v, want %v", got, defaultInteractiveFrameInterval)
	}

	future := time.Now().Add(defaultInteractiveBoostWindow + 50*time.Millisecond)
	if got := runner.effectiveFrameInterval(future); got != defaultMinFrameInterval {
		t.Fatalf("post-window effectiveFrameInterval = %v, want %v", got, defaultMinFrameInterval)
	}
}
