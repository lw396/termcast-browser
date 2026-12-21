package transport

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lw396/termcast-browser/internal/protocol"
)

const upgradeDrainTimeout = 2 * time.Second

type sessionSlot struct {
	sess         Session
	ctrlCancel   context.CancelFunc
	videoCancel  context.CancelFunc
	ctrlDone     chan struct{}
	inflightCtrl sync.WaitGroup
	upgraded     atomic.Bool
}

type SwitchableSession struct {
	ctrlIn     chan protocol.ControlMessage
	videoIn    chan VideoPacket
	videoDrops chan struct{}
	recvGate   gopVideoGate

	done      chan struct{}
	closeOnce sync.Once
	errState  sessionErrState

	mu           sync.Mutex
	active       *sessionSlot
	upgrading    bool
	upgradeDone  chan struct{}
	deferredErr  error
	closed       bool
	priorDropped uint64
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
	sw.active = sw.startSlot(initial, nil)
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
	baseDropped := s.priorDropped
	s.mu.Unlock()
	if active == nil {
		return VideoSendStats{DroppedFrames: baseDropped}
	}
	if provider, ok := active.sess.(VideoSendStatsProvider); ok {
		st := provider.VideoSendStats()
		st.DroppedFrames += baseDropped
		return st
	}
	return VideoSendStats{DroppedFrames: baseDropped}
}

func (s *SwitchableSession) PendingVideoFrames() int {
	total := len(s.videoIn)
	s.mu.Lock()
	active := s.active
	s.mu.Unlock()
	if active != nil {
		if provider, ok := active.sess.(PendingVideoProvider); ok {
			total += provider.PendingVideoFrames()
		}
	}
	return total
}

func (s *SwitchableSession) SendVideo(ctx context.Context, pkt VideoPacket) error {
	for {
		slot, err := s.acquireSendSlot(ctx, false)
		if err != nil {
			return err
		}
		err = slot.sess.SendVideo(ctx, pkt)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if s.shouldRetrySend(ctx, slot) {
			continue
		}
		return err
	}
}

func (s *SwitchableSession) RecvVideo(ctx context.Context) (VideoPacket, error) {
	return recvFromChan(ctx, s.done, s.videoIn, s.errState.get)
}

func (s *SwitchableSession) SendControl(ctx context.Context, msg protocol.ControlMessage) error {
	for {
		slot, err := s.acquireSendSlot(ctx, true)
		if err != nil {
			return err
		}
		err = slot.sess.SendControl(ctx, msg)
		slot.inflightCtrl.Done()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if s.shouldRetrySend(ctx, slot) {
			continue
		}
		return err
	}
}

func (s *SwitchableSession) RecvControl(ctx context.Context) (protocol.ControlMessage, error) {
	return recvFromChan(ctx, s.done, s.ctrlIn, s.errState.get)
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
	if s.closed {
		err := s.errState.get()
		s.mu.Unlock()
		return nil, err
	}
	if s.upgrading {
		s.mu.Unlock()
		return nil, errors.New("transport: upgrade already in progress")
	}
	s.upgrading = true
	s.upgradeDone = make(chan struct{})
	s.deferredErr = nil
	prev := s.active
	s.mu.Unlock()

	if prev != nil {
		prev.inflightCtrl.Wait()
	}

	s.mu.Lock()
	if s.closed || s.active != prev {
		s.upgrading = false
		upgradeDone := s.upgradeDone
		s.upgradeDone = nil
		err := s.errState.get()
		s.mu.Unlock()
		if upgradeDone != nil {
			close(upgradeDone)
		}
		return nil, err
	}
	s.mu.Unlock()

	return &PendingUpgrade{sw: s, slot: prev}, nil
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
		upgradeDone := s.upgradeDone
		s.upgradeDone = nil
		err := s.errState.get()
		s.mu.Unlock()
		if upgradeDone != nil {
			close(upgradeDone)
		}
		if next != nil {
			_ = next.Close()
		}
		return err
	}

	prevDrained := make(chan struct{})
	if prev != nil {
		if provider, ok := prev.sess.(VideoSendStatsProvider); ok {
			s.priorDropped += provider.VideoSendStats().DroppedFrames
		}
	}
	nextSlot := s.startSlot(next, prevDrained)
	prev.upgraded.Store(true)
	s.active = nextSlot
	s.upgrading = false
	s.deferredErr = nil
	upgradeDone := s.upgradeDone
	s.upgradeDone = nil
	s.mu.Unlock()

	if upgradeDone != nil {
		close(upgradeDone)
	}
	prev.videoCancel()
	go s.drainAndCloseSlot(prev, prevDrained)
	return nil
}

func (s *SwitchableSession) drainAndCloseSlot(prev *sessionSlot, prevDrained chan struct{}) {
	defer close(prevDrained)

	drainCtx, cancel := context.WithTimeout(context.Background(), upgradeDrainTimeout)
	defer cancel()

	halfClosed := false
	if ws, ok := prev.sess.(writeShutdowner); ok {
		halfClosed, _ = ws.FlushAndCloseWrite(drainCtx)
	}

	if !halfClosed {
		_ = prev.sess.Close()
	}

	select {
	case <-prev.ctrlDone:
	case <-s.done:
	case <-drainCtx.Done():
	}

	prev.ctrlCancel()
	if halfClosed {
		_ = prev.sess.Close()
	}
}

func (s *SwitchableSession) abortUpgrade(slot *sessionSlot) {
	s.mu.Lock()
	if s.active != slot || !s.upgrading {
		s.mu.Unlock()
		return
	}
	s.upgrading = false
	upgradeDone := s.upgradeDone
	s.upgradeDone = nil
	err := s.deferredErr
	s.deferredErr = nil
	s.mu.Unlock()

	if upgradeDone != nil {
		close(upgradeDone)
	}
	if err != nil {
		_ = s.closeWithErr(err)
	}
}

func (s *SwitchableSession) startSlot(sess Session, waitCtrl <-chan struct{}) *sessionSlot {
	ctrlCtx, ctrlCancel := context.WithCancel(context.Background())
	videoCtx, videoCancel := context.WithCancel(context.Background())
	slot := &sessionSlot{
		sess:        sess,
		ctrlCancel:  ctrlCancel,
		videoCancel: videoCancel,
		ctrlDone:    make(chan struct{}),
	}
	go s.pumpControl(ctrlCtx, slot, waitCtrl)
	go s.pumpVideo(videoCtx, slot)
	if notifier, ok := sess.(VideoDropNotifier); ok {
		go s.pumpDrops(videoCtx, notifier.VideoDrops())
	}
	return slot
}

func (s *SwitchableSession) pumpControl(ctx context.Context, slot *sessionSlot, waitCtrl <-chan struct{}) {
	defer close(slot.ctrlDone)
	if waitCtrl != nil {
		select {
		case <-waitCtrl:
		case <-s.done:
			return
		case <-ctx.Done():
			return
		}
	}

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
		_ = s.recvGate.enqueue(context.Background(), videoEnqueueTarget{
			ch:     s.videoIn,
			done:   s.done,
			errFn:  s.errState.get,
			onDrop: s.notifyVideoDrop,
		}, pkt)
	}
}

func (s *SwitchableSession) notifyVideoDrop() {
	notifyDrop(s.done, s.videoDrops)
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
			s.notifyVideoDrop()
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

func (s *SwitchableSession) acquireSendSlot(ctx context.Context, trackCtrl bool) (*sessionSlot, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s.mu.Lock()
		if s.closed || s.active == nil {
			err := s.errState.get()
			s.mu.Unlock()
			return nil, err
		}
		if !s.upgrading {
			slot := s.active
			if trackCtrl {
				slot.inflightCtrl.Add(1)
			}
			s.mu.Unlock()
			return slot, nil
		}
		waitCh := s.upgradeDone
		s.mu.Unlock()

		select {
		case <-waitCh:
		case <-s.done:
			return nil, s.errState.get()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (s *SwitchableSession) shouldRetrySend(ctx context.Context, slot *sessionSlot) bool {
	if slot.upgraded.Load() {
		return true
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return false
	}
	if slot.upgraded.Load() || s.active != slot {
		s.mu.Unlock()
		return true
	}
	if !s.upgrading {
		s.mu.Unlock()
		return false
	}
	waitCh := s.upgradeDone
	s.mu.Unlock()

	select {
	case <-waitCh:
		return slot.upgraded.Load()
	case <-s.done:
		return false
	case <-ctx.Done():
		return false
	}
}

func (s *SwitchableSession) closeWithErr(err error) error {
	var closeErr error
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.errState.record(err)
		active := s.active
		upgradeDone := s.upgradeDone
		s.upgradeDone = nil
		s.upgrading = false
		s.mu.Unlock()

		close(s.done)
		if upgradeDone != nil {
			close(upgradeDone)
		}
		if active != nil {
			active.videoCancel()
			active.ctrlCancel()
			closeErr = active.sess.Close()
		}
	})
	return closeErr
}
