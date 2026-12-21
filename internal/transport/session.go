package transport

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lw396/termcast-browser/internal/protocol"
)

type VideoPacket struct {
	Codec      string
	Data       []byte
	Timestamp  time.Duration
	KeyFrame   bool
	ReceivedAt time.Time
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

type PendingVideoProvider interface {
	PendingVideoFrames() int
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

func cloneValidatedVideoPacket(pkt VideoPacket) (VideoPacket, error) {
	if len(pkt.Codec) > 255 {
		return VideoPacket{}, fmt.Errorf("video codec name too long: %d", len(pkt.Codec))
	}
	return VideoPacket{
		Codec:      pkt.Codec,
		Data:       bytes.Clone(pkt.Data),
		Timestamp:  pkt.Timestamp,
		KeyFrame:   pkt.KeyFrame,
		ReceivedAt: pkt.ReceivedAt,
	}, nil
}

func notifyDrop(done <-chan struct{}, drops chan<- struct{}) {
	select {
	case <-done:
		return
	default:
	}
	select {
	case drops <- struct{}{}:
	default:
	}
}

func isInterFrameCodec(codec string) bool {
	return codec != "" && codec != "raw" && codec != "png"
}

func isTileCodec(codec string) bool {
	return codec == "tile"
}

func isVideoInterFrameCodec(codec string) bool {
	return isInterFrameCodec(codec) && !isTileCodec(codec)
}

type gopVideoGate struct {
	mu                    sync.Mutex
	awaitingVideoKeyFrame bool
	awaitingTileAnchor    bool
}

func (g *gopVideoGate) markBroken() {
	g.mu.Lock()
	g.awaitingVideoKeyFrame = true
	g.awaitingTileAnchor = true
	g.mu.Unlock()
}

func (g *gopVideoGate) enqueue(ctx context.Context, target videoEnqueueTarget, pkt VideoPacket) error {
	if err := checkSessionSendable(ctx, target.done, target.errFn); err != nil {
		return err
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	if pkt.Codec == "png" {
		g.enqueuePNGLocked(target, pkt)
		return nil
	}
	if !isInterFrameCodec(pkt.Codec) {
		g.enqueueStandaloneLocked(target, pkt)
		return nil
	}
	if isTileCodec(pkt.Codec) {
		g.enqueueTileLocked(target, pkt)
		return nil
	}
	if pkt.KeyFrame {
		g.awaitingVideoKeyFrame = false
		g.awaitingTileAnchor = true
		drainVideoQueue(target)
		return enqueueLatestVideo(ctx, target, pkt)
	}
	if g.awaitingVideoKeyFrame {
		recordVideoDrop(target)
		return nil
	}
	select {
	case target.ch <- pkt:
		return nil
	default:
		g.awaitingVideoKeyFrame = true
		recordVideoDrop(target)
		return nil
	}
}

func (g *gopVideoGate) enqueuePNGLocked(target videoEnqueueTarget, pkt VideoPacket) {
	select {
	case target.ch <- pkt:
		g.awaitingTileAnchor = false
		return
	default:
	}
	if target.onDrop != nil {
		target.onDrop()
	}
	if drainVideoQueueDetectingVideo(target) {
		g.awaitingVideoKeyFrame = true
	}
	select {
	case target.ch <- pkt:
		g.awaitingTileAnchor = false
	default:
		g.awaitingTileAnchor = true
	}
}

func (g *gopVideoGate) enqueueTileLocked(target videoEnqueueTarget, pkt VideoPacket) {
	if g.awaitingTileAnchor {
		recordVideoDrop(target)
		return
	}
	select {
	case target.ch <- pkt:
	default:
		g.awaitingTileAnchor = true
		recordVideoDrop(target)
	}
}

func (g *gopVideoGate) enqueueStandaloneLocked(target videoEnqueueTarget, pkt VideoPacket) {
	select {
	case target.ch <- pkt:
		return
	default:
	}
	if target.onDrop != nil {
		target.onDrop()
	}
	select {
	case evicted := <-target.ch:
		if target.dropCounter != nil {
			target.dropCounter.Add(1)
		}
		if isVideoInterFrameCodec(evicted.Codec) {
			g.awaitingVideoKeyFrame = true
		} else if isTileCodec(evicted.Codec) || evicted.Codec == "png" {
			g.awaitingTileAnchor = true
		}
	default:
	}
	select {
	case target.ch <- pkt:
	default:
	}
}

func drainVideoQueue(target videoEnqueueTarget) {
	_ = drainVideoQueueDetectingVideo(target)
}

func drainVideoQueueDetectingVideo(target videoEnqueueTarget) bool {
	evictedVideo := false
	for {
		select {
		case evicted := <-target.ch:
			if isVideoInterFrameCodec(evicted.Codec) {
				evictedVideo = true
			}
		default:
			return evictedVideo
		}
	}
}

func recordVideoDrop(target videoEnqueueTarget) {
	if target.dropCounter != nil {
		target.dropCounter.Add(1)
	}
	if target.onDrop != nil {
		target.onDrop()
	}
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
