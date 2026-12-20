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

	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/quic-go/quic-go"
)

const (
	quicVideoSeqSize   = 8
	quicVideoQueueSize = 1
)

type QUICSession struct {
	conn       *quic.Conn
	ctrlStream *quic.Stream

	ctrlIn     chan protocol.ControlMessage
	videoIn    chan VideoPacket
	ctrlOut    chan controlWriteReq
	videoOut   chan VideoPacket
	videoDrops chan struct{}

	loopCtx    context.Context
	loopCancel context.CancelFunc
	done       chan struct{}
	closeOnce  sync.Once

	errMu sync.Mutex
	err   error

	activeVideoMu       sync.Mutex
	activeVideo         *quic.SendStream
	activeVideoKeyFrame bool

	nextVideoSeq    atomic.Uint64
	lastRecvSeq     atomic.Uint64
	droppedVideoOut atomic.Uint64
}

func NewQUICSession(conn *quic.Conn, ctrlStream *quic.Stream) *QUICSession {
	loopCtx, loopCancel := context.WithCancel(context.Background())
	s := &QUICSession{
		conn:       conn,
		ctrlStream: ctrlStream,
		ctrlIn:     make(chan protocol.ControlMessage, defaultControlQueueSize),
		videoIn:    make(chan VideoPacket, defaultVideoQueueSize),
		ctrlOut:    make(chan controlWriteReq, defaultControlQueueSize),
		videoOut:   make(chan VideoPacket, quicVideoQueueSize),
		videoDrops: make(chan struct{}, 1),
		loopCtx:    loopCtx,
		loopCancel: loopCancel,
		done:       make(chan struct{}),
	}
	go s.ctrlReaderLoop()
	go s.ctrlWriterLoop()
	go s.videoWriterLoop()
	go s.videoAcceptLoop()
	return s
}

func (s *QUICSession) VideoDrops() <-chan struct{} {
	return s.videoDrops
}

func (s *QUICSession) VideoSendStats() VideoSendStats {
	return VideoSendStats{
		QueuedFrames:  len(s.videoOut),
		QueueCapacity: cap(s.videoOut),
		DroppedFrames: s.droppedVideoOut.Load(),
	}
}

func (s *QUICSession) SendVideo(ctx context.Context, pkt VideoPacket) error {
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

	if cloned.KeyFrame {
		s.cancelActiveVideo(false)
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
			s.cancelActiveVideo(cloned.KeyFrame)
			select {
			case <-s.videoOut:
				s.droppedVideoOut.Add(1)
			default:
			}
		}
	}
}

func (s *QUICSession) RecvVideo(ctx context.Context) (VideoPacket, error) {
	return recvFromChan(ctx, s.done, s.videoIn, s.sessionErr)
}

func (s *QUICSession) SendControl(ctx context.Context, msg protocol.ControlMessage) error {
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
		return s.sessionErr()
	case <-ctx.Done():
		return ctx.Err()
	case s.ctrlOut <- req:
	}

	return s.waitControlWrite(ctx, req.done)
}

func (s *QUICSession) RecvControl(ctx context.Context) (protocol.ControlMessage, error) {
	return recvFromChan(ctx, s.done, s.ctrlIn, s.sessionErr)
}

func (s *QUICSession) Close() error {
	return s.closeWithErr(ErrSessionClosed)
}

func (s *QUICSession) closeWithErr(err error) error {
	var closeErr error
	s.closeOnce.Do(func() {
		s.recordErr(normalizeQUICError(err))
		s.loopCancel()
		close(s.done)
		if s.conn != nil {
			closeErr = s.conn.CloseWithError(quicErrSessionClosed, "session closed")
		}
	})
	return closeErr
}

func normalizeQUICError(err error) error {
	if err == nil {
		return nil
	}
	if appErr, ok := errors.AsType[*quic.ApplicationError](err); ok && appErr.ErrorCode == quicErrSessionClosed {
		return io.EOF
	}
	return err
}

func (s *QUICSession) checkSendable(ctx context.Context) error {
	select {
	case <-s.done:
		return s.sessionErr()
	default:
	}
	return ctx.Err()
}

func (s *QUICSession) waitControlWrite(ctx context.Context, done <-chan error) error {
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-s.done:
		select {
		case err := <-done:
			return err
		default:
			return s.sessionErr()
		}
	}
}

func (s *QUICSession) recordErr(err error) {
	s.errMu.Lock()
	if s.err == nil {
		s.err = err
	}
	s.errMu.Unlock()
}

func (s *QUICSession) sessionErr() error {
	s.errMu.Lock()
	err := s.err
	s.errMu.Unlock()
	if err != nil {
		return err
	}
	return ErrSessionClosed
}

func (s *QUICSession) cancelActiveVideo(cancelKeyFrame bool) {
	s.activeVideoMu.Lock()
	stream := s.activeVideo
	isKey := s.activeVideoKeyFrame
	if stream != nil && (cancelKeyFrame || !isKey) {
		s.activeVideo = nil
	} else {
		stream = nil
	}
	s.activeVideoMu.Unlock()

	if stream != nil {
		stream.CancelWrite(quicErrVideoSuperseded)
	}
}

func (s *QUICSession) setActiveVideo(stream *quic.SendStream, keyFrame bool) {
	s.activeVideoMu.Lock()
	s.activeVideo = stream
	s.activeVideoKeyFrame = keyFrame
	s.activeVideoMu.Unlock()
}

func (s *QUICSession) clearActiveVideo(stream *quic.SendStream) {
	s.activeVideoMu.Lock()
	if s.activeVideo == stream {
		s.activeVideo = nil
		s.activeVideoKeyFrame = false
	}
	s.activeVideoMu.Unlock()
}

func (s *QUICSession) ctrlReaderLoop() {
	br := bufio.NewReader(s.ctrlStream)
	for {
		frame, err := readRawFrame(br)
		if err != nil {
			_ = s.closeWithErr(err)
			return
		}
		if frame.kind != frameTypeControl {
			_ = s.closeWithErr(fmt.Errorf("unexpected quic control frame type %d", frame.kind))
			return
		}
		msg, err := protocol.UnmarshalControlMessage(frame.payload)
		if err != nil {
			_ = s.closeWithErr(fmt.Errorf("unmarshal quic control message: %w", err))
			return
		}
		select {
		case s.ctrlIn <- msg:
		case <-s.done:
			return
		}
	}
}

func (s *QUICSession) ctrlWriterLoop() {
	bw := bufio.NewWriter(s.ctrlStream)
	for {
		select {
		case <-s.done:
			return
		case req := <-s.ctrlOut:
			err := writeBufferedFrame(bw, rawFrame{kind: frameTypeControl, payload: req.payload})
			req.done <- normalizeQUICError(err)
			if err != nil {
				_ = s.closeWithErr(err)
				return
			}
		}
	}
}

func (s *QUICSession) videoWriterLoop() {
	for {
		select {
		case <-s.done:
			return
		case pkt := <-s.videoOut:
			if !s.writeVideoUniStream(pkt) {
				return
			}
		}
	}
}

func (s *QUICSession) writeVideoUniStream(pkt VideoPacket) bool {
	stream, err := s.conn.OpenUniStreamSync(s.loopCtx)
	if err != nil {
		if s.loopCtx.Err() == nil {
			_ = s.closeWithErr(err)
		}
		return false
	}

	s.setActiveVideo(stream, pkt.KeyFrame)
	defer s.clearActiveVideo(stream)

	seq := s.nextVideoSeq.Add(1)
	err = writeQUICVideoStreamPayload(stream, seq, pkt)
	if err == nil {
		err = stream.Close()
	}
	if err == nil {
		return true
	}
	if _, ok := errors.AsType[*quic.StreamError](err); ok {
		return true
	}
	if s.loopCtx.Err() == nil {
		_ = s.closeWithErr(err)
	}
	return false
}

func (s *QUICSession) videoAcceptLoop() {
	for {
		stream, err := s.conn.AcceptUniStream(s.loopCtx)
		if err != nil {
			if s.loopCtx.Err() == nil {
				_ = s.closeWithErr(err)
			}
			return
		}
		go s.readVideoUniStream(stream)
	}
}

func (s *QUICSession) readVideoUniStream(stream *quic.ReceiveStream) {
	br := bufio.NewReader(stream)
	var seqBuf [quicVideoSeqSize]byte
	if _, err := io.ReadFull(br, seqBuf[:]); err != nil {
		s.notifyVideoDrop()
		return
	}
	seq := binary.BigEndian.Uint64(seqBuf[:])

	frame, err := readRawFrame(br)
	if err != nil || frame.kind != frameTypeVideo {
		s.notifyVideoDrop()
		return
	}
	pkt, err := decodeVideoPacket(frame.payload)
	if err != nil {
		s.notifyVideoDrop()
		return
	}

	prevSeq, accepted := s.advanceRecvSeq(seq)
	if !accepted {
		return
	}
	if prevSeq > 0 && seq > prevSeq+1 && !pkt.KeyFrame {
		s.notifyVideoDrop()
	}
	s.enqueueLatestVideo(pkt)
}

func (s *QUICSession) advanceRecvSeq(seq uint64) (uint64, bool) {
	for {
		prev := s.lastRecvSeq.Load()
		if seq <= prev {
			return prev, false
		}
		if s.lastRecvSeq.CompareAndSwap(prev, seq) {
			return prev, true
		}
	}
}

func (s *QUICSession) enqueueLatestVideo(pkt VideoPacket) {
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

func (s *QUICSession) notifyVideoDrop() {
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

func writeQUICVideoStreamPayload(w io.Writer, seq uint64, pkt VideoPacket) error {
	payload := encodeVideoPacket(pkt)
	if len(payload) > maxFramePayloadSize {
		return fmt.Errorf("video payload too large: %d", len(payload))
	}

	buf := make([]byte, quicVideoSeqSize+frameHeaderSize+len(payload))
	binary.BigEndian.PutUint64(buf[0:quicVideoSeqSize], seq)
	buf[quicVideoSeqSize] = frameTypeVideo
	binary.BigEndian.PutUint32(buf[quicVideoSeqSize+1:quicVideoSeqSize+frameHeaderSize], uint32(len(payload)))
	copy(buf[quicVideoSeqSize+frameHeaderSize:], payload)

	_, err := w.Write(buf)
	return err
}
