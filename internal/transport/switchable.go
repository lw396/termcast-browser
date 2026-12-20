package transport

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/lw396/termcast-browser/internal/protocol"
)

type sessionSlot struct {
	sess     Session
	cancel   context.CancelFunc
	upgraded atomic.Bool
}

type SwitchableSession struct {
	ctrlIn     chan protocol.ControlMessage
	videoIn    chan VideoPacket
	videoDrops chan struct{}

	done      chan struct{}
	closeOnce sync.Once

	mu           sync.Mutex
	active       *sessionSlot
	upgrading    bool
	deferredErr  error
	closed       bool
	closeErr     error
	upgradeCount int
}

type PendingUpgrade struct {
	sw   *SwitchableSession
	slot *sessionSlot
	done atomic.Bool
}

func NewSwitchableSession(initial Session) *SwitchableSession {
	sw := &SwitchableSession{
		ctrlIn:     make(chan protocol.ControlMessage, defaultControlQueueSize),
		videoIn:    make(chan VideoPacket, defaultVideoQueueSize),
		videoDrops: make(chan struct{}, 1),
		done:       make(chan struct{}),
	}
	sw.mu.Lock()
	sw.active = sw.startSlot(initial)
	sw.mu.Unlock()
	return sw
}

func (s *SwitchableSession) VideoDrops() <-chan struct{} {
	return s.videoDrops
}

func (s *SwitchableSession) Done() <-chan struct{} {
	return s.done
}

func (s *SwitchableSession) VideoSendStats() VideoSendStats {
	s.mu.Lock()
	active := s.active
	s.mu.Unlock()
	if active == nil {
		return VideoSendStats{}
	}
	if provider, ok := active.sess.(VideoSendStatsProvider); ok {
		return provider.VideoSendStats()
	}
	return VideoSendStats{}
}

func (s *SwitchableSession) SendVideo(ctx context.Context, pkt VideoPacket) error {
	return s.sendWithRetry(ctx, func(sess Session) error {
		return sess.SendVideo(ctx, pkt)
	})
}

func (s *SwitchableSession) RecvVideo(ctx context.Context) (VideoPacket, error) {
	return recvFromChan(ctx, s.done, s.videoIn, s.sessionErr)
}

func (s *SwitchableSession) SendControl(ctx context.Context, msg protocol.ControlMessage) error {
	return s.sendWithRetry(ctx, func(sess Session) error {
		return sess.SendControl(ctx, msg)
	})
}

func (s *SwitchableSession) RecvControl(ctx context.Context) (protocol.ControlMessage, error) {
	return recvFromChan(ctx, s.done, s.ctrlIn, s.sessionErr)
}

func (s *SwitchableSession) Upgrade(next Session) error {
	pending, err := s.BeginUpgrade()
	if err != nil {
		if next != nil {
			_ = next.Close()
		}
		return err
	}
	return pending.Commit(next)
}

func (s *SwitchableSession) BeginUpgrade() (*PendingUpgrade, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, s.sessionErrLocked()
	}
	if s.upgrading {
		return nil, errors.New("transport: upgrade already in progress")
	}
	s.upgrading = true
	s.deferredErr = nil
	return &PendingUpgrade{sw: s, slot: s.active}, nil
}

func (p *PendingUpgrade) Commit(next Session) error {
	if !p.done.CompareAndSwap(false, true) {
		if next != nil {
			_ = next.Close()
		}
		return errors.New("transport: pending upgrade already finished")
	}
	return p.sw.commitUpgrade(p.slot, next)
}

func (p *PendingUpgrade) Abort() {
	if !p.done.CompareAndSwap(false, true) {
		return
	}
	p.sw.abortUpgrade(p.slot)
}

func (s *SwitchableSession) Close() error {
	return s.closeWithErr(ErrSessionClosed)
}

func (s *SwitchableSession) commitUpgrade(prev *sessionSlot, next Session) error {
	s.mu.Lock()
	if s.closed || s.active != prev {
		s.upgrading = false
		err := s.sessionErrLocked()
		s.mu.Unlock()
		if next != nil {
			_ = next.Close()
		}
		return err
	}

	nextSlot := s.startSlot(next)
	prev.upgraded.Store(true)
	s.active = nextSlot
	s.upgrading = false
	s.deferredErr = nil
	s.upgradeCount++
	s.mu.Unlock()

	prev.cancel()
	go func() { _ = prev.sess.Close() }()
	return nil
}

func (s *SwitchableSession) abortUpgrade(slot *sessionSlot) {
	s.mu.Lock()
	if s.active != slot || !s.upgrading {
		s.mu.Unlock()
		return
	}
	s.upgrading = false
	err := s.deferredErr
	s.deferredErr = nil
	s.mu.Unlock()

	if err != nil {
		_ = s.closeWithErr(err)
	}
}

func (s *SwitchableSession) startSlot(sess Session) *sessionSlot {
	pumpCtx, cancel := context.WithCancel(context.Background())
	slot := &sessionSlot{
		sess:   sess,
		cancel: cancel,
	}
	go s.pumpControl(pumpCtx, slot)
	go s.pumpVideo(pumpCtx, slot)
	if notifier, ok := sess.(VideoDropNotifier); ok {
		go s.pumpDrops(pumpCtx, notifier.VideoDrops())
	}
	return slot
}

func (s *SwitchableSession) pumpControl(ctx context.Context, slot *sessionSlot) {
	for {
		msg, err := slot.sess.RecvControl(ctx)
		if err != nil {
			s.handleSlotErr(slot, err)
			return
		}
		select {
		case s.ctrlIn <- msg:
			continue
		default:
		}
		select {
		case s.ctrlIn <- msg:
		case <-s.done:
			return
		case <-ctx.Done():
			return
		}
	}
}

func (s *SwitchableSession) pumpVideo(ctx context.Context, slot *sessionSlot) {
	for {
		pkt, err := slot.sess.RecvVideo(ctx)
		if err != nil {
			s.handleSlotErr(slot, err)
			return
		}
		s.enqueueLatestVideo(pkt)
	}
}

func (s *SwitchableSession) pumpDrops(ctx context.Context, drops <-chan struct{}) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.done:
			return
		case _, ok := <-drops:
			if !ok {
				return
			}
			select {
			case s.videoDrops <- struct{}{}:
			default:
			}
		}
	}
}

func (s *SwitchableSession) enqueueLatestVideo(pkt VideoPacket) {
	for {
		select {
		case <-s.done:
			return
		case s.videoIn <- pkt:
			return
		default:
			select {
			case <-s.videoIn:
			default:
			}
		}
	}
}

func (s *SwitchableSession) handleSlotErr(slot *sessionSlot, err error) {
	if slot.upgraded.Load() {
		return
	}
	s.mu.Lock()
	if s.closed || s.active != slot || slot.upgraded.Load() {
		s.mu.Unlock()
		return
	}
	if s.upgrading {
		if s.deferredErr == nil {
			s.deferredErr = err
		}
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	_ = s.closeWithErr(err)
}

func (s *SwitchableSession) sendWithRetry(ctx context.Context, fn func(Session) error) error {
	for range 2 {
		slot, err := s.currentSlot(ctx)
		if err != nil {
			return err
		}
		err = fn(slot.sess)
		if err == nil {
			return nil
		}
		if slot.upgraded.Load() {
			continue
		}
		return err
	}
	return s.sessionErr()
}

func (s *SwitchableSession) currentSlot(ctx context.Context) (*sessionSlot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.active == nil {
		return nil, s.sessionErrLocked()
	}
	return s.active, nil
}

func (s *SwitchableSession) closeWithErr(err error) error {
	var closeErr error
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		if s.closeErr == nil {
			s.closeErr = err
		}
		active := s.active
		s.mu.Unlock()

		close(s.done)
		if active != nil {
			active.cancel()
			closeErr = active.sess.Close()
		}
	})
	return closeErr
}

func (s *SwitchableSession) sessionErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionErrLocked()
}

func (s *SwitchableSession) sessionErrLocked() error {
	if s.closeErr != nil {
		return s.closeErr
	}
	return ErrSessionClosed
}

func recvFromChan[T any](ctx context.Context, done <-chan struct{}, ch <-chan T, errFn func() error) (T, error) {
	var zero T
	select {
	case item := <-ch:
		return item, nil
	default:
	}

	select {
	case item := <-ch:
		return item, nil
	case <-ctx.Done():
		return zero, ctx.Err()
	case <-done:
		select {
		case item := <-ch:
			return item, nil
		default:
			return zero, errFn()
		}
	}
}
