package transport

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lw396/termcast-browser/internal/protocol"
)

type VideoPacket struct {
	Codec     string
	Data      []byte
	Timestamp time.Duration
	KeyFrame  bool
}

type Session interface {
	SendVideo(ctx context.Context, pkt VideoPacket) error
	RecvVideo(ctx context.Context) (VideoPacket, error)
	SendControl(ctx context.Context, msg protocol.ControlMessage) error
	RecvControl(ctx context.Context) (protocol.ControlMessage, error)
	Close() error
}

type VideoDropNotifier interface {
	VideoDrops() <-chan struct{}
}

type VideoSendStats struct {
	QueuedFrames  int
	QueueCapacity int
	DroppedFrames uint64
}

type VideoSendStatsProvider interface {
	VideoSendStats() VideoSendStats
}

type writeCloser interface {
	CloseWrite() error
}

type writeShutdowner interface {
	FlushAndCloseWrite(ctx context.Context) (bool, error)
}

type sessionErrState struct {
	mu  sync.Mutex
	err error
}

func (e *sessionErrState) record(err error) {
	e.mu.Lock()
	if e.err == nil {
		e.err = err
	}
	e.mu.Unlock()
}

func (e *sessionErrState) get() error {
	e.mu.Lock()
	err := e.err
	e.mu.Unlock()
	if err != nil {
		return err
	}
	return ErrSessionClosed
}

type videoEnqueueTarget struct {
	ch          chan VideoPacket
	done        <-chan struct{}
	errFn       func() error
	dropCounter *atomic.Uint64
	onDrop      func()
}

func enqueueLatestVideo(ctx context.Context, target videoEnqueueTarget, pkt VideoPacket) error {
	for {
		select {
		case <-target.done:
			if target.errFn != nil {
				return target.errFn()
			}
			return ErrSessionClosed
		default:
		}
		select {
		case <-target.done:
			if target.errFn != nil {
				return target.errFn()
			}
			return ErrSessionClosed
		case <-ctx.Done():
			return ctx.Err()
		case target.ch <- pkt:
			return nil
		default:
			if target.onDrop != nil {
				target.onDrop()
			}
			select {
			case <-target.ch:
				if target.dropCounter != nil {
					target.dropCounter.Add(1)
				}
			default:
			}
		}
	}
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

func checkSessionSendable(ctx context.Context, done <-chan struct{}, errFn func() error) error {
	select {
	case <-done:
		return errFn()
	default:
	}
	return ctx.Err()
}

func waitControlWrite(ctx context.Context, done <-chan struct{}, writeDone <-chan error, errFn func() error) error {
	select {
	case err := <-writeDone:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-done:
		select {
		case err := <-writeDone:
			return err
		default:
			return errFn()
		}
	}
}
