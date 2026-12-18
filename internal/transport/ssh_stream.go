package transport

import (
	"context"
	"io"

	"github.com/lw396/termcast-browser/internal/protocol"
)

type StreamSession struct {
	r io.Reader
	w io.Writer
	c io.Closer
}

func NewStreamSession(r io.Reader, w io.Writer, c io.Closer) *StreamSession {
	return &StreamSession{r: r, w: w, c: c}
}

func (s *StreamSession) SendVideo(_ context.Context, _ VideoPacket) error {
	return ErrNotImplemented
}

func (s *StreamSession) RecvVideo(_ context.Context) (VideoPacket, error) {
	return VideoPacket{}, ErrNotImplemented
}

func (s *StreamSession) SendControl(_ context.Context, _ protocol.ControlMessage) error {
	return ErrNotImplemented
}

func (s *StreamSession) RecvControl(_ context.Context) (protocol.ControlMessage, error) {
	return protocol.ControlMessage{}, ErrNotImplemented
}

func (s *StreamSession) Close() error {
	if s.c == nil {
		return nil
	}
	return s.c.Close()
}
