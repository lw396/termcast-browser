package attach

import (
	"cmp"
	"time"

	"github.com/lw396/termcast-browser/internal/protocol"
)

const defaultMouseMoveInterval = 16 * time.Millisecond

type mouseMoveCoalescer struct {
	interval   time.Duration
	now        func() time.Time
	lastSentAt time.Time
	pending    *protocol.ControlMessage
	timer      *time.Timer
	armed      bool
}

func newMouseMoveCoalescer(interval time.Duration, now func() time.Time) *mouseMoveCoalescer {
	if now == nil {
		now = time.Now
	}
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	return &mouseMoveCoalescer{
		interval: cmp.Or(interval, defaultMouseMoveInterval),
		now:      now,
		timer:    timer,
	}
}

func (c *mouseMoveCoalescer) close() {
	if c == nil || c.timer == nil {
		return
	}
	c.stopTimer()
	c.pending = nil
}

func (c *mouseMoveCoalescer) timerCh() <-chan time.Time {
	if c == nil || !c.armed {
		return nil
	}
	return c.timer.C
}

func (c *mouseMoveCoalescer) submitMove(msg protocol.ControlMessage) (protocol.ControlMessage, bool) {
	return c.submitMouse(msg)
}

func (c *mouseMoveCoalescer) submitMouse(msg protocol.ControlMessage) (protocol.ControlMessage, bool) {
	now := c.now()
	if c.pending == nil && (c.lastSentAt.IsZero() || now.Sub(c.lastSentAt) >= c.interval) {
		c.stopTimer()
		c.lastSentAt = now
		return msg, true
	}

	if c.pending != nil && canMergePendingMouse(c.pending, msg) {
		mergePendingMouse(c.pending, msg)
		return protocol.ControlMessage{}, false
	}

	if c.pending != nil {
		flushed := *c.pending
		cp := cloneMouseControl(msg)
		c.pending = &cp
		c.lastSentAt = now
		c.armTimerLocked(now)
		return flushed, true
	}

	cp := cloneMouseControl(msg)
	c.pending = &cp
	c.armTimerLocked(now)
	return protocol.ControlMessage{}, false
}

func (c *mouseMoveCoalescer) armTimerLocked(now time.Time) {
	if c.armed {
		return
	}
	wait := max(time.Millisecond, c.lastSentAt.Add(c.interval).Sub(now))
	c.timer.Reset(wait)
	c.armed = true
}

func canMergePendingMouse(pending *protocol.ControlMessage, next protocol.ControlMessage) bool {
	if pending.Mouse == nil || next.Mouse == nil {
		return false
	}
	if pending.Mouse.Action != next.Mouse.Action || pending.Mouse.Modifiers != next.Mouse.Modifiers {
		return false
	}
	return pending.Mouse.Action == protocol.MouseWheel || pending.Mouse.Button == next.Mouse.Button
}

func mergePendingMouse(pending *protocol.ControlMessage, next protocol.ControlMessage) {
	if next.Mouse.Action == protocol.MouseWheel {
		pending.Mouse.X = next.Mouse.X
		pending.Mouse.Y = next.Mouse.Y
		pending.Mouse.DeltaX += next.Mouse.DeltaX
		pending.Mouse.DeltaY += next.Mouse.DeltaY
		return
	}
	*pending.Mouse = *next.Mouse
}

func cloneMouseControl(msg protocol.ControlMessage) protocol.ControlMessage {
	if msg.Mouse != nil {
		cp := *msg.Mouse
		msg.Mouse = &cp
	}
	return msg
}

func (c *mouseMoveCoalescer) flush() (protocol.ControlMessage, bool) {
	if c == nil {
		return protocol.ControlMessage{}, false
	}
	c.stopTimer()
	if c.pending == nil {
		return protocol.ControlMessage{}, false
	}
	msg := *c.pending
	c.pending = nil
	c.lastSentAt = c.now()
	return msg, true
}

func (c *mouseMoveCoalescer) stopTimer() {
	c.armed = false
	if !c.timer.Stop() {
		select {
		case <-c.timer.C:
		default:
		}
	}
}

func isCanvasMouseMove(msg protocol.ControlMessage) bool {
	return msg.Type == protocol.MessageTypeMouse &&
		msg.Mouse != nil &&
		msg.Mouse.Action == protocol.MouseMove
}

func isCoalescableCanvasMouse(msg protocol.ControlMessage) bool {
	return msg.Type == protocol.MessageTypeMouse &&
		msg.Mouse != nil &&
		(msg.Mouse.Action == protocol.MouseMove || msg.Mouse.Action == protocol.MouseWheel)
}
