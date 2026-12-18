package transport

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/lw396/termcast-browser/internal/protocol"
)

const (
	defaultVideoQueueSize   = 4
	defaultControlQueueSize = 64
	videoHeaderMinSize      = 10
	videoFlagKeyFrame       = 1 << 0
)

var ErrSessionClosed = errors.New("transport: session closed")

type controlWriteReq struct {
	payload []byte
	done    chan error
}

type StreamSession struct {
	r io.Reader
	w io.Writer
	c io.Closer

	ctrlIn   chan protocol.ControlMessage
	videoIn  chan VideoPacket
	ctrlOut  chan controlWriteReq
	videoOut chan VideoPacket

	done      chan struct{}
	closeOnce sync.Once
	errMu     sync.Mutex
	err       error
}

func NewStreamSession(r io.Reader, w io.Writer, c io.Closer) *StreamSession {
	s := &StreamSession{
		r:        r,
		w:        w,
		c:        c,
		ctrlIn:   make(chan protocol.ControlMessage, defaultControlQueueSize),
		videoIn:  make(chan VideoPacket, defaultVideoQueueSize),
		ctrlOut:  make(chan controlWriteReq, defaultControlQueueSize),
		videoOut: make(chan VideoPacket, defaultVideoQueueSize),
		done:     make(chan struct{}),
	}
	go s.readerLoop()
	go s.writerLoop()
	return s
}

func (s *StreamSession) SendVideo(ctx context.Context, pkt VideoPacket) error {
	if len(pkt.Codec) > 255 {
		return fmt.Errorf("video codec name too long: %d", len(pkt.Codec))
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	cloned := VideoPacket{
		Codec:     pkt.Codec,
		Data:      bytes.Clone(pkt.Data),
		Timestamp: pkt.Timestamp,
		KeyFrame:  pkt.KeyFrame,
	}
	for {
		select {
		case <-s.done:
			return s.sessionErr()
		case <-ctx.Done():
			return ctx.Err()
		case s.videoOut <- cloned:
			return nil
		default:
			select {
			case <-s.videoOut:
			default:
			}
		}
	}
}

func (s *StreamSession) RecvVideo(ctx context.Context) (VideoPacket, error) {
	select {
	case pkt := <-s.videoIn:
		return pkt, nil
	default:
	}

	select {
	case pkt := <-s.videoIn:
		return pkt, nil
	case <-ctx.Done():
		return VideoPacket{}, ctx.Err()
	case <-s.done:
		select {
		case pkt := <-s.videoIn:
			return pkt, nil
		default:
			return VideoPacket{}, s.sessionErr()
		}
	}
}

func (s *StreamSession) SendControl(ctx context.Context, msg protocol.ControlMessage) error {
	payload, err := msg.Marshal()
	if err != nil {
		return fmt.Errorf("marshal control message: %w", err)
	}

	req := controlWriteReq{
		payload: payload,
		done:    make(chan error, 1),
	}
	select {
	case <-s.done:
		return s.sessionErr()
	case <-ctx.Done():
		return ctx.Err()
	case s.ctrlOut <- req:
	}

	select {
	case err := <-req.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-s.done:
		select {
		case err := <-req.done:
			return err
		default:
			return s.sessionErr()
		}
	}
}

func (s *StreamSession) RecvControl(ctx context.Context) (protocol.ControlMessage, error) {
	select {
	case msg := <-s.ctrlIn:
		return msg, nil
	default:
	}

	select {
	case msg := <-s.ctrlIn:
		return msg, nil
	case <-ctx.Done():
		return protocol.ControlMessage{}, ctx.Err()
	case <-s.done:
		select {
		case msg := <-s.ctrlIn:
			return msg, nil
		default:
			return protocol.ControlMessage{}, s.sessionErr()
		}
	}
}

func (s *StreamSession) Close() error {
	var closeErr error
	s.closeOnce.Do(func() {
		s.recordErr(ErrSessionClosed)
		close(s.done)
		if s.c != nil {
			closeErr = s.c.Close()
		}
	})
	return closeErr
}

func (s *StreamSession) fail(err error) {
	s.closeOnce.Do(func() {
		s.recordErr(err)
		close(s.done)
		if s.c != nil {
			_ = s.c.Close()
		}
	})
}

func (s *StreamSession) recordErr(err error) {
	s.errMu.Lock()
	if s.err == nil {
		s.err = err
	}
	s.errMu.Unlock()
}

func (s *StreamSession) sessionErr() error {
	s.errMu.Lock()
	err := s.err
	s.errMu.Unlock()
	if err != nil {
		return err
	}
	return ErrSessionClosed
}

func (s *StreamSession) readerLoop() {
	br := bufio.NewReader(s.r)
	for {
		frame, err := readRawFrame(br)
		if err != nil {
			s.fail(err)
			return
		}
		if err := s.dispatchInbound(frame); err != nil {
			s.fail(err)
			return
		}
	}
}

func (s *StreamSession) dispatchInbound(frame rawFrame) error {
	switch frame.kind {
	case frameTypeControl:
		msg, err := protocol.UnmarshalControlMessage(frame.payload)
		if err != nil {
			return fmt.Errorf("unmarshal control message: %w", err)
		}
		select {
		case s.ctrlIn <- msg:
			return nil
		case <-s.done:
			return s.sessionErr()
		}
	case frameTypeVideo:
		pkt, err := decodeVideoPacket(frame.payload)
		if err != nil {
			return err
		}
		s.pushInboundVideo(pkt)
		return nil
	default:
		return fmt.Errorf("unknown frame type %d", frame.kind)
	}
}

func (s *StreamSession) pushInboundVideo(pkt VideoPacket) {
	for {
		select {
		case s.videoIn <- pkt:
			return
		case <-s.done:
			return
		default:
			select {
			case <-s.videoIn:
			default:
			}
		}
	}
}

func (s *StreamSession) writerLoop() {
	bw := bufio.NewWriter(s.w)
	for {
		if !s.flushPriorityControl(bw) {
			return
		}

		select {
		case <-s.done:
			return
		case req := <-s.ctrlOut:
			if !s.writeControlReq(bw, req) {
				return
			}
		case pkt := <-s.videoOut:
			if !s.writeVideoPkt(bw, pkt) {
				return
			}
		}
	}
}

func (s *StreamSession) flushPriorityControl(bw *bufio.Writer) bool {
	for {
		select {
		case <-s.done:
			return false
		case req := <-s.ctrlOut:
			if !s.writeControlReq(bw, req) {
				return false
			}
		default:
			return true
		}
	}
}

func (s *StreamSession) writeControlReq(bw *bufio.Writer, req controlWriteReq) bool {
	err := writeBufferedFrame(bw, rawFrame{kind: frameTypeControl, payload: req.payload})
	req.done <- err
	if err != nil {
		s.fail(err)
		return false
	}
	return true
}

func (s *StreamSession) writeVideoPkt(bw *bufio.Writer, pkt VideoPacket) bool {
	payload, err := encodeVideoPacket(pkt)
	if err != nil {
		s.fail(err)
		return false
	}
	if err := writeBufferedFrame(bw, rawFrame{kind: frameTypeVideo, payload: payload}); err != nil {
		s.fail(err)
		return false
	}
	return true
}

func writeBufferedFrame(bw *bufio.Writer, frame rawFrame) error {
	if err := writeRawFrame(bw, frame); err != nil {
		return err
	}
	return bw.Flush()
}

func encodeVideoPacket(pkt VideoPacket) ([]byte, error) {
	if len(pkt.Codec) > 255 {
		return nil, fmt.Errorf("video codec name too long: %d", len(pkt.Codec))
	}

	buf := make([]byte, videoHeaderMinSize+len(pkt.Codec)+len(pkt.Data))
	if pkt.KeyFrame {
		buf[0] = videoFlagKeyFrame
	}
	binary.BigEndian.PutUint64(buf[1:9], uint64(pkt.Timestamp))
	buf[9] = byte(len(pkt.Codec))
	copy(buf[10:10+len(pkt.Codec)], pkt.Codec)
	copy(buf[10+len(pkt.Codec):], pkt.Data)
	return buf, nil
}

func decodeVideoPacket(payload []byte) (VideoPacket, error) {
	if len(payload) < videoHeaderMinSize {
		return VideoPacket{}, fmt.Errorf("video packet too short: %d", len(payload))
	}

	codecLen := int(payload[9])
	if len(payload) < videoHeaderMinSize+codecLen {
		return VideoPacket{}, fmt.Errorf("video packet truncated codec: %d", len(payload))
	}

	dataStart := videoHeaderMinSize + codecLen
	return VideoPacket{
		Codec:     string(payload[10:dataStart]),
		Data:      bytes.Clone(payload[dataStart:]),
		Timestamp: time.Duration(binary.BigEndian.Uint64(payload[1:9])),
		KeyFrame:  payload[0]&videoFlagKeyFrame != 0,
	}, nil
}
