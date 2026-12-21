package transport

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/lw396/termcast-browser/internal/protocol"
)

const (
	frameTypeClientHello    byte = 1
	frameTypeServerHello    byte = 2
	frameTypeControl        byte = 3
	frameTypeVideo          byte = 4
	frameTypeQUICAuth       byte = 5
	frameTypeQUICAuthAck    byte = 6
	frameTypeQUICAuthCommit byte = 7
	frameTypeQUICAuthDone   byte = 8

	frameHeaderSize     = 5
	maxFramePayloadSize = 64 << 20
)

type rawFrame struct {
	kind    byte
	payload []byte
}

type HandshakeResult struct {
	Client protocol.ClientHello
	Server protocol.ServerHello
}

type deadliner interface {
	SetDeadline(t time.Time) error
}

func ClientHandshake(ctx context.Context, conn io.ReadWriter, hello protocol.ClientHello) (protocol.ServerHello, error) {
	if err := ctx.Err(); err != nil {
		return protocol.ServerHello{}, err
	}
	defer watchHandshakeDeadline(ctx, conn)()

	payload, err := hello.Marshal()
	if err != nil {
		return protocol.ServerHello{}, fmt.Errorf("marshal client hello: %w", err)
	}
	if err := writeRawFrame(conn, rawFrame{kind: frameTypeClientHello, payload: payload}); err != nil {
		return protocol.ServerHello{}, fmt.Errorf("write client hello: %w", err)
	}

	frame, err := readRawFrame(conn)
	if err != nil {
		return protocol.ServerHello{}, fmt.Errorf("read server hello: %w", err)
	}
	if frame.kind != frameTypeServerHello {
		return protocol.ServerHello{}, fmt.Errorf("unexpected handshake frame type %d", frame.kind)
	}

	serverHello, err := protocol.UnmarshalServerHello(frame.payload)
	if err != nil {
		return protocol.ServerHello{}, fmt.Errorf("unmarshal server hello: %w", err)
	}
	if serverHello.Error != "" {
		return serverHello, errors.New(serverHello.Error)
	}
	return serverHello, nil
}

func ServerHandshake(
	ctx context.Context,
	conn io.ReadWriter,
	accept func(protocol.ClientHello) protocol.ServerHello,
) (HandshakeResult, error) {
	if err := ctx.Err(); err != nil {
		return HandshakeResult{}, err
	}
	defer watchHandshakeDeadline(ctx, conn)()

	frame, err := readRawFrame(conn)
	if err != nil {
		return HandshakeResult{}, fmt.Errorf("read client hello: %w", err)
	}
	if frame.kind != frameTypeClientHello {
		return HandshakeResult{}, fmt.Errorf("unexpected handshake frame type %d", frame.kind)
	}

	clientHello, err := protocol.UnmarshalClientHello(frame.payload)
	if err != nil {
		return HandshakeResult{}, fmt.Errorf("unmarshal client hello: %w", err)
	}

	serverHello := accept(clientHello)
	payload, err := serverHello.Marshal()
	if err != nil {
		return HandshakeResult{}, fmt.Errorf("marshal server hello: %w", err)
	}
	if err := writeRawFrame(conn, rawFrame{kind: frameTypeServerHello, payload: payload}); err != nil {
		return HandshakeResult{}, fmt.Errorf("write server hello: %w", err)
	}

	res := HandshakeResult{Client: clientHello, Server: serverHello}
	if serverHello.Error != "" {
		return res, errors.New(serverHello.Error)
	}
	return res, nil
}

func ForwardClientHello(src io.Reader, dst io.Writer, enrich func(*protocol.ClientHello)) error {
	var kindBuf [1]byte
	if _, err := io.ReadFull(src, kindBuf[:]); err != nil {
		return err
	}
	if kindBuf[0] != frameTypeClientHello {
		_, err := dst.Write(kindBuf[:])
		return err
	}

	var lenBuf [frameHeaderSize - 1]byte
	if _, err := io.ReadFull(src, lenBuf[:]); err != nil {
		return err
	}
	size := binary.BigEndian.Uint32(lenBuf[:])
	if size > maxFramePayloadSize {
		_, err := dst.Write(append(kindBuf[:], lenBuf[:]...))
		return err
	}

	payload := make([]byte, size)
	if _, err := io.ReadFull(src, payload); err != nil {
		return err
	}

	hello, err := protocol.UnmarshalClientHello(payload)
	if err != nil {
		return writeRawFrame(dst, rawFrame{kind: frameTypeClientHello, payload: payload})
	}
	if enrich != nil {
		enrich(&hello)
	}
	enriched, err := hello.Marshal()
	if err != nil {
		return writeRawFrame(dst, rawFrame{kind: frameTypeClientHello, payload: payload})
	}
	return writeRawFrame(dst, rawFrame{kind: frameTypeClientHello, payload: enriched})
}

func watchHandshakeDeadline(ctx context.Context, conn any) func() {
	d, ok := conn.(deadliner)
	if !ok {
		return func() {}
	}

	fired := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(fired)
		_ = d.SetDeadline(time.Now())
	})
	return func() {
		if stop() {
			return
		}
		<-fired
		_ = d.SetDeadline(time.Time{})
	}
}

func writeRawFrame(w io.Writer, frame rawFrame) error {
	if len(frame.payload) > maxFramePayloadSize {
		return fmt.Errorf("frame payload too large: %d", len(frame.payload))
	}

	buf := make([]byte, frameHeaderSize+len(frame.payload))
	buf[0] = frame.kind
	binary.BigEndian.PutUint32(buf[1:frameHeaderSize], uint32(len(frame.payload)))
	copy(buf[frameHeaderSize:], frame.payload)

	_, err := w.Write(buf)
	return err
}

func readRawFrame(r io.Reader) (rawFrame, error) {
	var hdr [frameHeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return rawFrame{}, err
	}

	size := binary.BigEndian.Uint32(hdr[1:frameHeaderSize])
	if size > maxFramePayloadSize {
		return rawFrame{}, fmt.Errorf("frame payload exceeds limit: %d", size)
	}

	payload := make([]byte, size)
	if _, err := io.ReadFull(r, payload); err != nil {
		return rawFrame{}, err
	}
	return rawFrame{kind: hdr[0], payload: payload}, nil
}
