package chrome

import (
	"context"
	"sync"
	"time"
)

const defaultMinFrameInterval = 33 * time.Millisecond

type screencastAck struct {
	sessionID string
	frameID   int64
}

type ackPacer struct {
	minInterval time.Duration
	now         func() time.Time
	send        func(screencastAck)
	wakeCh      chan struct{}

	mu        sync.Mutex
	lastAckAt time.Time
	queue     []screencastAck
	stopped   bool
}

func newAckPacer(minInterval time.Duration, now func() time.Time, send func(screencastAck)) *ackPacer {
	if now == nil {
		now = time.Now
	}
	return &ackPacer{
		minInterval: minInterval,
		now:         now,
		send:        send,
		wakeCh:      make(chan struct{}, 1),
	}
}

func (p *ackPacer) enqueue(ack screencastAck) {
	if p.minInterval <= 0 {
		p.send(ack)
		return
	}

	now := p.now()
	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return
	}
	if len(p.queue) == 0 && (p.lastAckAt.IsZero() || now.Sub(p.lastAckAt) >= p.minInterval) {
		p.lastAckAt = now
		p.mu.Unlock()
		p.send(ack)
		return
	}

	p.queue = append(p.queue, ack)
	p.mu.Unlock()

	select {
	case p.wakeCh <- struct{}{}:
	default:
	}
}

func (p *ackPacer) reset() {
	p.mu.Lock()
	p.lastAckAt = time.Time{}
	p.queue = nil
	p.mu.Unlock()
	select {
	case p.wakeCh <- struct{}{}:
	default:
	}
}

func (p *ackPacer) run(ctx context.Context) {
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer func() {
		stopTimer(timer)
		p.mu.Lock()
		p.stopped = true
		p.queue = nil
		p.mu.Unlock()
	}()

	armed := false
	for {
		var timerCh <-chan time.Time
		if armed {
			timerCh = timer.C
		}
		select {
		case <-ctx.Done():
			return
		case <-p.wakeCh:
			armed = p.armTimer(timer)
		case <-timerCh:
			armed = false
			if ack, ok := p.popNext(); ok {
				p.send(ack)
			}
			armed = p.armTimer(timer)
		}
	}
}

func (p *ackPacer) armTimer(timer *time.Timer) bool {
	stopTimer(timer)
	p.mu.Lock()
	if len(p.queue) == 0 || p.stopped {
		p.mu.Unlock()
		return false
	}
	dueAt := p.lastAckAt.Add(p.minInterval)
	wait := max(time.Duration(0), dueAt.Sub(p.now()))
	p.mu.Unlock()
	timer.Reset(wait)
	return true
}

func (p *ackPacer) popNext() (screencastAck, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.queue) == 0 || p.stopped {
		return screencastAck{}, false
	}
	ack := p.queue[0]
	p.queue = p.queue[1:]
	if len(p.queue) == 0 {
		p.queue = nil
	}
	p.lastAckAt = p.now()
	return ack, true
}

func stopTimer(t *time.Timer) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
}

func (r *captureRunner) sendScreencastAck(ack screencastAck) {
	ackCtx, cancel := context.WithTimeout(r.client.clientCtx, cdpOpTimeout)
	defer cancel()
	_ = r.client.sendAsync(ackCtx, cdpRequest{
		Method:    "Page.screencastFrameAck",
		SessionID: ack.sessionID,
		Params:    map[string]any{"sessionId": ack.frameID},
	})
}

func (r *captureRunner) isDuplicateRawBase64(sessionID string, gen uint64, data string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastRawBase64 != "" &&
		r.lastRawSession == sessionID &&
		r.lastRawGen == gen &&
		r.lastRawBase64 == data
}

func (r *captureRunner) recordRawBase64(sessionID string, gen uint64, data string) {
	r.mu.Lock()
	r.lastRawSession = sessionID
	r.lastRawGen = gen
	r.lastRawBase64 = data
	r.mu.Unlock()
}
