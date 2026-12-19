package media

import (
	"bufio"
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
	mu     sync.Mutex
	spec   codecSpec
	bin    string
	proc   *ffmpegProc
	closed bool
}

func NewFFmpegDecoder(cfg DecoderConfig) (*FFmpegDecoder, error) {
	cfg.Codec = cmp.Or(cfg.Codec, CodecH264)
	spec, err := lookupCodecSpec(cfg.Codec)
	if err != nil {
		return nil, err
	}
	bin, err := resolveFFmpegBinary(cfg.FFmpegBin)
	if err != nil {
		return nil, err
	}
	return &FFmpegDecoder{
		spec: spec,
		bin:  bin,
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

	codec := cmp.Or(pkt.Codec, d.spec.codec)
	spec, err := lookupCodecSpec(codec)
	if err != nil {
		return nil, err
	}

	hasHeader := isStreamHeader(spec, pkt.Data)
	if d.proc == nil || spec.codec != d.spec.codec {
		if !hasHeader {
			return nil, ErrAwaitingKeyFrame
		}
		d.spec = spec
		if err := d.restartLocked(); err != nil {
			return nil, err
		}
	} else if hasHeader {
		if err := d.restartLocked(); err != nil {
			return nil, err
		}
	}

	if _, err := d.proc.stdin.Write(pkt.Data); err != nil {
		return nil, d.proc.wrapError("write packet", err)
	}

	frame, err := readPAMFrame(d.proc.stdout)
	if err != nil {
		return nil, d.proc.wrapError("read decoded frame", err)
	}
	frame.Timestamp = pkt.Timestamp
	return frame, nil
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

	return proc.stop()
}

func (d *FFmpegDecoder) restartLocked() error {
	if d.proc != nil {
		_ = d.proc.stop()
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
			hdr.width, _ = strconv.Atoi(strings.TrimSpace(val))
		case "HEIGHT":
			hdr.height, _ = strconv.Atoi(strings.TrimSpace(val))
		case "DEPTH":
			hdr.depth, _ = strconv.Atoi(strings.TrimSpace(val))
		}
	}
}
