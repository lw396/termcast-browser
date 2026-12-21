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
	now := c.now()
	if c.lastSentAt.IsZero() || now.Sub(c.lastSentAt) >= c.interval {
		c.stopTimer()
		c.pending = nil
		c.lastSentAt = now
		return msg, true
	}

	msgCopy := msg
	c.pending = &msgCopy
	if !c.armed {
		wait := max(time.Millisecond, c.lastSentAt.Add(c.interval).Sub(now))
		c.timer.Reset(wait)
		c.armed = true
	}
	return protocol.ControlMessage{}, false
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
