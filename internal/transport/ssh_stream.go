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
	"sync/atomic"
	"time"

	"github.com/lw396/termcast-browser/internal/protocol"
)

const (
	defaultVideoQueueSize   = 16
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
	conn io.ReadWriteCloser

	ctrlIn     chan protocol.ControlMessage
	videoIn    chan VideoPacket
	ctrlOut    chan controlWriteReq
	videoOut   chan VideoPacket
	videoDrops chan struct{}
	sendGate   gopVideoGate
	recvGate   gopVideoGate

	done            chan struct{}
	closeOnce       sync.Once
	writeStop       chan struct{}
	writeStopOnce   sync.Once
	writeStopped    atomic.Bool
	writerDone      chan struct{}
	writeHalfClosed atomic.Bool
	writeCloseErr   sessionErrState
	errState        sessionErrState
	droppedVideoOut atomic.Uint64
}

func NewStreamSession(conn io.ReadWriteCloser) *StreamSession {
	s := &StreamSession{
		conn:       conn,
		ctrlIn:     make(chan protocol.ControlMessage, defaultControlQueueSize),
		videoIn:    make(chan VideoPacket, defaultVideoQueueSize),
		ctrlOut:    make(chan controlWriteReq, defaultControlQueueSize),
		videoOut:   make(chan VideoPacket, defaultVideoQueueSize),
		videoDrops: make(chan struct{}, 1),
		done:       make(chan struct{}),
		writeStop:  make(chan struct{}),
		writerDone: make(chan struct{}),
	}
	go s.readerLoop()
	go s.writerLoop()
	return s
}

func (s *StreamSession) VideoDrops() <-chan struct{} {
	return s.videoDrops
}

func (s *StreamSession) notifyVideoDrop() {
	select {
	case <-s.done:
		return
	default:
	}
	select {
	case s.videoDrops <- struct{}{}:
	default:
	}
}

func (s *StreamSession) SendVideo(ctx context.Context, pkt VideoPacket) error {
	if len(pkt.Codec) > 255 {
		return fmt.Errorf("video codec name too long: %d", len(pkt.Codec))
	}
	if err := s.checkSendable(ctx); err != nil {
		return err
	}

	cloned := VideoPacket{
		Codec:     pkt.Codec,
		Data:      bytes.Clone(pkt.Data),
		Timestamp: pkt.Timestamp,
		KeyFrame:  pkt.KeyFrame,
	}
	return s.sendGate.enqueue(ctx, videoEnqueueTarget{
		ch:          s.videoOut,
		done:        s.done,
		errFn:       s.errState.get,
		dropCounter: &s.droppedVideoOut,
	}, cloned)
}

func (s *StreamSession) VideoSendStats() VideoSendStats {
	return VideoSendStats{
		QueuedFrames:  len(s.videoOut),
		QueueCapacity: cap(s.videoOut),
		DroppedFrames: s.droppedVideoOut.Load(),
	}
}

func (s *StreamSession) RecvVideo(ctx context.Context) (VideoPacket, error) {
	return recvFromChan(ctx, s.done, s.videoIn, s.errState.get)
}

func (s *StreamSession) SendControl(ctx context.Context, msg protocol.ControlMessage) error {
	if err := s.checkSendable(ctx); err != nil {
		return err
	}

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
		return s.errState.get()
	case <-s.writeStop:
		return ErrSessionClosed
	case <-ctx.Done():
		return ctx.Err()
	case s.ctrlOut <- req:
	}

	return waitControlWrite(ctx, s.done, req.done, s.errState.get)
}

func (s *StreamSession) RecvControl(ctx context.Context) (protocol.ControlMessage, error) {
	return recvFromChan(ctx, s.done, s.ctrlIn, s.errState.get)
}

func (s *StreamSession) FlushAndCloseWrite(ctx context.Context) (bool, error) {
	s.writeStopOnce.Do(func() {
		s.writeStopped.Store(true)
		close(s.writeStop)
	})

	select {
	case <-s.writerDone:
		if !s.writeHalfClosed.Load() {
			return false, nil
		}
		if err := s.writeCloseErr.get(); !errors.Is(err, ErrSessionClosed) {
			return true, err
		}
		return true, nil
	case <-s.done:
		return false, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func (s *StreamSession) Close() error {
	return s.closeWithErr(ErrSessionClosed)
}

func (s *StreamSession) closeWithErr(err error) error {
	var closeErr error
	s.closeOnce.Do(func() {
		s.errState.record(err)
		close(s.done)
		if s.conn != nil {
			closeErr = s.conn.Close()
		}
	})
	return closeErr
}

func (s *StreamSession) checkSendable(ctx context.Context) error {
	if s.writeStopped.Load() {
		return ErrSessionClosed
	}
	return checkSessionSendable(ctx, s.done, s.errState.get)
}

func (s *StreamSession) readerLoop() {
	br := bufio.NewReader(s.conn)
	for {
		frame, err := readRawFrame(br)
		if err != nil {
			_ = s.closeWithErr(err)
			return
		}
		if err := s.dispatchInbound(frame); err != nil {
			_ = s.closeWithErr(err)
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
			return s.errState.get()
		}
	case frameTypeVideo:
		pkt, err := decodeVideoPacket(frame.payload)
		if err != nil {
			return err
		}
		_ = s.recvGate.enqueue(context.Background(), videoEnqueueTarget{
			ch:     s.videoIn,
			done:   s.done,
			errFn:  s.errState.get,
			onDrop: s.notifyVideoDrop,
		}, pkt)
		return nil
	default:
		return fmt.Errorf("unknown frame type %d", frame.kind)
	}
}

func (s *StreamSession) writerLoop() {
	defer close(s.writerDone)
	bw := bufio.NewWriter(s.conn)
	for {
		if !s.flushPriorityControl(bw) {
			return
		}

		select {
		case <-s.done:
			return
		case <-s.writeStop:
			s.finishWriteShutdown(bw)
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

func (s *StreamSession) finishWriteShutdown(bw *bufio.Writer) {
	if !s.flushPriorityControl(bw) {
		return
	}
	if wc, ok := s.conn.(writeCloser); ok {
		s.writeHalfClosed.Store(true)
		if err := wc.CloseWrite(); err != nil {
			s.writeCloseErr.record(err)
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
		_ = s.closeWithErr(err)
		return false
	}
	return true
}

func (s *StreamSession) writeVideoPkt(bw *bufio.Writer, pkt VideoPacket) bool {
	payload := encodeVideoPacket(pkt)
	if err := writeBufferedFrame(bw, rawFrame{kind: frameTypeVideo, payload: payload}); err != nil {
		_ = s.closeWithErr(err)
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

func encodeVideoPacket(pkt VideoPacket) []byte {
	buf := make([]byte, videoHeaderMinSize+len(pkt.Codec)+len(pkt.Data))
	if pkt.KeyFrame {
		buf[0] = videoFlagKeyFrame
	}
	binary.BigEndian.PutUint64(buf[1:9], uint64(pkt.Timestamp))
	buf[9] = byte(len(pkt.Codec))
	copy(buf[videoHeaderMinSize:videoHeaderMinSize+len(pkt.Codec)], pkt.Codec)
	copy(buf[videoHeaderMinSize+len(pkt.Codec):], pkt.Data)
	return buf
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
		Codec:     string(payload[videoHeaderMinSize:dataStart]),
		Data:      bytes.Clone(payload[dataStart:]),
		Timestamp: time.Duration(binary.BigEndian.Uint64(payload[1:9])),
		KeyFrame:  payload[0]&videoFlagKeyFrame != 0,
	}, nil
}
