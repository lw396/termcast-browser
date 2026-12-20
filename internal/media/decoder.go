package media

import (
	"bufio"
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
)

type DecoderConfig struct {
	Codec     Codec
	FFmpegBin string
}

type Decoder interface {
	Decode(pkt *EncodedPacket) (*Frame, error)
	Close() error
}

type FFmpegDecoder struct {
	mu           sync.Mutex
	codec        Codec
	spec         codecSpec
	bin          string
	proc         *ffmpegProc
	streamHeader []byte
	closed       bool
}

func NewFFmpegDecoder(cfg DecoderConfig) (*FFmpegDecoder, error) {
	cfg.Codec = cmp.Or(cfg.Codec, DefaultCodec)
	spec, err := lookupCodecSpec(cfg.Codec)
	if err != nil {
		return nil, err
	}
	bin, err := resolveFFmpegBinary(cfg.FFmpegBin)
	if err != nil {
		return nil, err
	}
	return &FFmpegDecoder{
		codec: cfg.Codec,
		spec:  spec,
		bin:   bin,
	}, nil
}

func (d *FFmpegDecoder) Decode(pkt *EncodedPacket) (*Frame, error) {
	if pkt == nil || len(pkt.Data) == 0 {
		return nil, errors.New("media: empty encoded packet")
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if d.closed {
		return nil, errors.New("media: decoder closed")
	}

	codec := cmp.Or(pkt.Codec, d.codec)
	spec, err := lookupCodecSpec(codec)
	if err != nil {
		return nil, err
	}

	payload, err := d.preparePacketLocked(codec, spec, pkt.Data)
	if err != nil {
		return nil, err
	}

	if _, err := d.proc.stdin.Write(payload); err != nil {
		wrapped := d.proc.wrapError("write packet", err)
		d.resetProcLocked()
		return nil, wrapped
	}

	frame, err := readPAMFrame(d.proc.stdout)
	if err != nil {
		wrapped := d.proc.wrapError("read decoded frame", err)
		d.resetProcLocked()
		return nil, wrapped
	}
	frame.Timestamp = pkt.Timestamp
	return frame, nil
}

func (d *FFmpegDecoder) resetProcLocked() {
	if d.proc != nil {
		d.proc.stop()
		d.proc = nil
	}
	d.streamHeader = nil
}

func (d *FFmpegDecoder) preparePacketLocked(codec Codec, spec codecSpec, data []byte) ([]byte, error) {
	hasHeader := isStreamHeader(spec, data)
	if d.proc == nil || codec != d.codec {
		if !hasHeader {
			return nil, ErrAwaitingKeyFrame
		}
		d.codec = codec
		d.spec = spec
		d.streamHeader = extractStreamHeader(spec, data)
		if err := d.restartLocked(); err != nil {
			return nil, err
		}
		return data, nil
	}
	if !hasHeader {
		return data, nil
	}
	if len(d.streamHeader) > 0 && bytes.HasPrefix(data, d.streamHeader) && len(data) > len(d.streamHeader) {
		return data[len(d.streamHeader):], nil
	}
	d.streamHeader = extractStreamHeader(spec, data)
	if err := d.restartLocked(); err != nil {
		return nil, err
	}
	return data, nil
}

func extractStreamHeader(spec codecSpec, data []byte) []byte {
	if spec.container == "ivf" {
		if len(data) < ivfHeaderSize {
			return nil
		}
		return bytes.Clone(data[:ivfHeaderSize])
	}
	if len(data) < flvHeaderSize {
		return nil
	}
	offset := flvHeaderSize
	for offset+flvTagHeaderSize <= len(data) {
		tagType := data[offset]
		tagSize := int(data[offset+1])<<16 | int(data[offset+2])<<8 | int(data[offset+3])
		payloadStart := offset + flvTagHeaderSize
		nextOffset := payloadStart + tagSize + flvPrevTagSize
		if nextOffset > len(data) {
			return nil
		}
		if tagType == flvTagTypeVideo && tagSize >= 2 && data[payloadStart+1] == 1 {
			return bytes.Clone(data[:offset])
		}
		offset = nextOffset
	}
	return nil
}

func (d *FFmpegDecoder) Close() error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	proc := d.proc
	d.proc = nil
	d.mu.Unlock()

	proc.stop()
	return nil
}

func (d *FFmpegDecoder) restartLocked() error {
	if d.proc != nil {
		d.proc.stop()
		d.proc = nil
	}

	proc, err := startFFmpegProc("decoder", d.bin, buildDecoderArgs(d.spec))
	if err != nil {
		return err
	}
	d.proc = proc
	return nil
}

func buildDecoderArgs(spec codecSpec) []string {
	return []string{
		"-hide_banner",
		"-loglevel", "error",
		"-flags", "low_delay",
		"-probesize", "32",
		"-analyzeduration", "0",
		"-fpsprobesize", "0",
		"-threads", "1",
		"-f", spec.container,
		"-i", "pipe:0",
		"-fps_mode", "passthrough",
		"-fflags", "+flush_packets",
		"-f", "image2pipe",
		"-c:v", "pam",
		"-pix_fmt", "rgba",
		"pipe:1",
	}
}

type pamHeader struct {
	width  int
	height int
	depth  int
}

func readPAMFrame(r *bufio.Reader) (*Frame, error) {
	hdr, err := readPAMHeader(r)
	if err != nil {
		return nil, err
	}
	if hdr.width <= 0 || hdr.height <= 0 || hdr.depth != 4 {
		return nil, fmt.Errorf("media: unexpected PAM dimensions %dx%d depth=%d", hdr.width, hdr.height, hdr.depth)
	}

	data := make([]byte, hdr.width*hdr.height*4)
	if _, err := io.ReadFull(r, data); err != nil {
		return nil, err
	}
	return &Frame{
		Width:  hdr.width,
		Height: hdr.height,
		Stride: hdr.width * 4,
		Format: PixelFormatRGBA,
		Data:   data,
	}, nil
}

func readPAMHeader(r *bufio.Reader) (pamHeader, error) {
	magic, err := r.ReadString('\n')
	if err != nil {
		return pamHeader{}, err
	}
	if strings.TrimSpace(magic) != "P7" {
		return pamHeader{}, fmt.Errorf("media: unexpected PAM magic %q", strings.TrimSpace(magic))
	}

	var hdr pamHeader
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return pamHeader{}, err
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "ENDHDR" {
			return hdr, nil
		}
		key, val, ok := strings.Cut(trimmed, " ")
		if !ok {
			continue
		}
		switch key {
		case "WIDTH":
			v, err := strconv.Atoi(strings.TrimSpace(val))
			if err != nil {
				return pamHeader{}, fmt.Errorf("media: invalid PAM WIDTH %q: %w", val, err)
			}
			hdr.width = v
		case "HEIGHT":
			v, err := strconv.Atoi(strings.TrimSpace(val))
			if err != nil {
				return pamHeader{}, fmt.Errorf("media: invalid PAM HEIGHT %q: %w", val, err)
			}
			hdr.height = v
		case "DEPTH":
			v, err := strconv.Atoi(strings.TrimSpace(val))
			if err != nil {
				return pamHeader{}, fmt.Errorf("media: invalid PAM DEPTH %q: %w", val, err)
			}
			hdr.depth = v
		}
	}
}
