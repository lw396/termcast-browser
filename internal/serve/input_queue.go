package serve

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/transport"
)

const maxQueuedControlEvents = 256

type controlDispatchQueue struct {
	mu     sync.Mutex
	items  []protocol.ControlMessage
	notify chan struct{}
	closed bool
}

func newControlDispatchQueue() *controlDispatchQueue {
	return &controlDispatchQueue{
		notify: make(chan struct{}, 1),
	}
}

func (q *controlDispatchQueue) push(msg protocol.ControlMessage) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	if !q.tryCoalesceTailLocked(msg) {
		if len(q.items) >= maxQueuedControlEvents {
			q.dropOldestCoalescableLocked()
		}
		q.items = append(q.items, cloneControlMessage(msg))
	}
	q.mu.Unlock()

	select {
	case q.notify <- struct{}{}:
	default:
	}
}

func (q *controlDispatchQueue) tryCoalesceTailLocked(msg protocol.ControlMessage) bool {
	if len(q.items) == 0 {
		return false
	}
	tail := &q.items[len(q.items)-1]
	switch msg.Type {
	case protocol.MessageTypeMouse:
		return coalesceMouseEvent(tail, msg)
	case protocol.MessageTypeResize:
		if tail.Type == protocol.MessageTypeResize && msg.Resize != nil {
			cp := *msg.Resize
			tail.Resize = &cp
			return true
		}
	}
	return false
}

func coalesceMouseEvent(tail *protocol.ControlMessage, next protocol.ControlMessage) bool {
	if tail.Type != protocol.MessageTypeMouse || tail.Mouse == nil || next.Mouse == nil {
		return false
	}
	if tail.Mouse.Action != next.Mouse.Action || tail.Mouse.Modifiers != next.Mouse.Modifiers {
		return false
	}
	switch next.Mouse.Action {
	case protocol.MouseMove:
		if tail.Mouse.Button != next.Mouse.Button {
			return false
		}
		*tail.Mouse = *next.Mouse
		return true
	case protocol.MouseWheel:
		tail.Mouse.X = next.Mouse.X
		tail.Mouse.Y = next.Mouse.Y
		tail.Mouse.DeltaX += next.Mouse.DeltaX
		tail.Mouse.DeltaY += next.Mouse.DeltaY
		return true
	default:
		return false
	}
}

func (q *controlDispatchQueue) dropOldestCoalescableLocked() {
	for i, item := range q.items {
		if item.Type == protocol.MessageTypeMouse && item.Mouse != nil &&
			(item.Mouse.Action == protocol.MouseMove || item.Mouse.Action == protocol.MouseWheel) {
			q.items = append(q.items[:i], q.items[i+1:]...)
			return
		}
	}
	q.items = q.items[1:]
}

func (q *controlDispatchQueue) pop(ctx context.Context) (protocol.ControlMessage, bool) {
	for {
		q.mu.Lock()
		if len(q.items) > 0 {
			msg := q.items[0]
			copy(q.items, q.items[1:])
			q.items = q.items[:len(q.items)-1]
			q.mu.Unlock()
			return msg, true
		}
		closed := q.closed
		q.mu.Unlock()
		if closed {
			return protocol.ControlMessage{}, false
		}

		select {
		case <-ctx.Done():
			return protocol.ControlMessage{}, false
		case <-q.notify:
		}
	}
}

func (q *controlDispatchQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

func cloneControlMessage(msg protocol.ControlMessage) protocol.ControlMessage {
	if msg.Mouse != nil {
		cp := *msg.Mouse
		msg.Mouse = &cp
	}
	if msg.Resize != nil {
		cp := *msg.Resize
		msg.Resize = &cp
	}
	return msg
}

func isImmediateControlMessage(t protocol.MessageType) bool {
	switch t {
	case protocol.MessageTypeNetworkFeedback, protocol.MessageTypeRequestKeyFrame, protocol.MessageTypeTakeover:
		return true
	default:
		return false
	}
}

func (d *Daemon) pumpControlMessages(ctx context.Context, sess transport.Session, handler controlHandler) error {
	queue := newControlDispatchQueue()
	workerCtx, cancelWorker := context.WithCancel(ctx)
	workerErrCh := make(chan error, 1)

	go func() {
		defer close(workerErrCh)
		for {
			msg, ok := queue.pop(workerCtx)
			if !ok {
				return
			}
			if err := handler.dispatchQueued(workerCtx, msg); err != nil {
				workerErrCh <- err
				cancelWorker()
				return
			}
		}
	}()

	var readErr error
	for {
		msg, err := sess.RecvControl(workerCtx)
		if err != nil {
			readErr = err
			break
		}
		if isImmediateControlMessage(msg.Type) {
			if err := handler.handleImmediate(workerCtx, msg); err != nil {
				readErr = err
				break
			}
			continue
		}
		queue.push(msg)
	}

	queue.close()
	workerErr := <-workerErrCh
	cancelWorker()
	if workerErr != nil {
		return workerErr
	}
	return readErr
}

func (h controlHandler) dispatchQueued(ctx context.Context, msg protocol.ControlMessage) error {
	var err error
	if h.dispatchFunc != nil {
		err = h.dispatchFunc(ctx, msg)
	} else {
		err = h.handle(ctx, msg)
	}
	if err == nil {
		return nil
	}
	if errors.Is(err, chrome.ErrClientClosed) {
		return fmt.Errorf("%w: %w", errBrowserDisconnected, err)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

func (h controlHandler) handleImmediate(ctx context.Context, msg protocol.ControlMessage) error {
	switch msg.Type {
	case protocol.MessageTypeNetworkFeedback:
		if msg.NetworkFeedback != nil && h.adaptive != nil {
			h.adaptive.observeFeedback(*msg.NetworkFeedback)
		}
		return nil
	case protocol.MessageTypeRequestKeyFrame:
		signalNonBlocking(h.pliCh)
		return nil
	case protocol.MessageTypeTakeover:
		if msg.Takeover == nil {
			return nil
		}
		if err := h.client.SetAgentPaused(msg.Takeover.Space, msg.Takeover.Paused); errors.Is(err, chrome.ErrClientClosed) {
			return fmt.Errorf("%w: %w", errBrowserDisconnected, err)
		}
		return nil
	default:
		return nil
	}
}
