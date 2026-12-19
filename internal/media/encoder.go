package media

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"
)

const (
	defaultEncodeFPS     = 30
	defaultBitrateKbps   = 2500
	flvHeaderSize        = 13
	flvTagHeaderSize     = 11
	flvPrevTagSize       = 4
	flvTagTypeVideo      = 9
	ivfHeaderSize        = 32
	ivfFrameHeaderSize   = 12
	maxStderrCaptureSize = 4096
)

type EncoderConfig struct {
	Codec       Codec
	Width       int
	Height      int
	FPS         int
	BitrateKbps int
	FFmpegBin   string
}

type Encoder interface {
	Encode(frame *Frame) (*EncodedPacket, error)
	Reconfigure(width, height int) error
	Close() error
}

type ffmpegProc struct {
	role   string
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
	stderr *limitedBuffer
}

func (p *ffmpegProc) stop() error {
	if p == nil {
		return nil
	}
	_ = p.stdin.Close()
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	_ = p.cmd.Wait()
	return nil
}

func (p *ffmpegProc) wrapError(op string, err error) error {
	if p != nil {
		if msg := p.stderr.String(); msg != "" {
			return fmt.Errorf("media: %s %s: %w (ffmpeg stderr: %s)", p.role, op, err, msg)
		}
	}
	return fmt.Errorf("media: %s %s: %w", p.role, op, err)
}

type limitedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buf.Len() < maxStderrCaptureSize {
		rem := maxStderrCaptureSize - b.buf.Len()
		b.buf.Write(p[:min(len(p), rem)])
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(b.buf.String())
}

type FFmpegEncoder struct {
	mu           sync.Mutex
	cfg          EncoderConfig
	spec         codecSpec
	bin          string
	width        int
	height       int
	proc         *ffmpegProc
	streamHeader []byte
	closed       bool
}

func NewFFmpegEncoder(cfg EncoderConfig) (*FFmpegEncoder, error) {
	cfg.Codec = cmp.Or(cfg.Codec, CodecH264)
	spec, err := lookupCodecSpec(cfg.Codec)
	if err != nil {
		return nil, err
	}
	cfg.FPS = cmp.Or(cfg.FPS, defaultEncodeFPS)
	cfg.BitrateKbps = cmp.Or(cfg.BitrateKbps, defaultBitrateKbps)

	bin, err := resolveFFmpegBinary(cfg.FFmpegBin)
	if err != nil {
		return nil, err
	}

	enc := &FFmpegEncoder{
		cfg:  cfg,
		spec: spec,
		bin:  bin,
	}
	if cfg.Width > 0 && cfg.Height > 0 {
		w, h := normalizeEvenDims(cfg.Width, cfg.Height)
		if err := enc.startLocked(w, h); err != nil {
			return nil, err
		}
	}
	return enc, nil
}

func (e *FFmpegEncoder) Encode(frame *Frame) (*EncodedPacket, error) {
	if frame == nil {
		return nil, errors.New("media: nil frame")
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	if e.closed {
		return nil, errors.New("media: encoder closed")
	}

	wantW, wantH := normalizeEvenDims(frame.Width, frame.Height)
	if e.proc == nil || e.width != wantW || e.height != wantH {
		if err := e.startLocked(wantW, wantH); err != nil {
			return nil, err
		}
	}

	rawRGBA, err := packEvenRGBA(frame, e.width, e.height)
	if err != nil {
		return nil, err
	}
	if _, err := e.proc.stdin.Write(rawRGBA); err != nil {
		return nil, e.proc.wrapError("write raw frame", err)
	}

	coded, err := e.readEncodedFrameLocked()
	if err != nil {
		return nil, e.proc.wrapError("read encoded packet", err)
	}
	return &EncodedPacket{
		Codec:     e.cfg.Codec,
		Data:      coded.data,
		Timestamp: frame.Timestamp,
		KeyFrame:  coded.keyFrame,
	}, nil
}

func (e *FFmpegEncoder) Reconfigure(width, height int) error {
	if width <= 0 || height <= 0 {
		return fmt.Errorf("media: invalid dimensions %dx%d", width, height)
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	if e.closed {
		return errors.New("media: encoder closed")
	}
	w, h := normalizeEvenDims(width, height)
	return e.startLocked(w, h)
}

func (e *FFmpegEncoder) Close() error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	e.closed = true
	proc := e.proc
	e.proc = nil
	e.mu.Unlock()

	return proc.stop()
}

func (e *FFmpegEncoder) startLocked(width, height int) error {
	if e.proc != nil {
		_ = e.proc.stop()
		e.proc = nil
	}

	args := buildEncoderArgs(e.cfg, e.spec, width, height)
	proc, err := startFFmpegProc("encoder", e.bin, args)
	if err != nil {
		return err
	}

	e.proc = proc
	e.width = width
	e.height = height
	e.streamHeader = nil
	return nil
}

func (e *FFmpegEncoder) readEncodedFrameLocked() (codedFrame, error) {
	needHeader := len(e.streamHeader) == 0

	var coded codedFrame
	var err error
	if e.spec.container == "flv" {
		coded, err = readFLVPacket(e.proc.stdout, needHeader)
	} else {
		coded, err = readIVFPacket(e.proc.stdout, needHeader)
	}
	if err != nil {
		return codedFrame{}, err
	}

	if needHeader && len(coded.header) > 0 {
		e.streamHeader = coded.header
	}
	// Prepend cached stream header on subsequent keyframes so a decoder can recover after dropped packets.
	if !needHeader && coded.keyFrame && len(e.streamHeader) > 0 {
		combined := make([]byte, len(e.streamHeader)+len(coded.data))
		copy(combined, e.streamHeader)
		copy(combined[len(e.streamHeader):], coded.data)
		coded.data = combined
	}
	return coded, nil
}

func buildEncoderArgs(cfg EncoderConfig, spec codecSpec, width, height int) []string {
	args := []string{
		"-hide_banner",
		"-loglevel", "error",
		"-f", "rawvideo",
		"-pix_fmt", "rgba",
		"-s", fmt.Sprintf("%dx%d", width, height),
		"-r", strconv.Itoa(cfg.FPS),
		"-i", "pipe:0",
	}

	bitrate := fmt.Sprintf("%dk", cfg.BitrateKbps)
	if cfg.Codec == CodecH264 {
		args = append(args,
			"-c:v", "libx264",
			"-preset", "ultrafast",
			"-tune", "zerolatency",
			"-pix_fmt", "yuv420p",
			"-b:v", bitrate,
			"-maxrate", bitrate,
			"-bufsize", bitrate,
			"-bf", "0",
			"-g", strconv.Itoa(cfg.FPS),
		)
	} else {
		args = append(args,
			"-c:v", "libvpx",
			"-deadline", "realtime",
			"-cpu-used", "8",
			"-lag-in-frames", "0",
			"-error-resilient", "1",
			"-pix_fmt", "yuv420p",
			"-b:v", bitrate,
			"-g", strconv.Itoa(cfg.FPS),
		)
	}
	return append(args, "-flush_packets", "1", "-f", spec.container, "pipe:1")
}

func startFFmpegProc(role, bin string, args []string) (*ffmpegProc, error) {
	cmd := exec.Command(bin, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("media: ffmpeg stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("media: ffmpeg stdout pipe: %w", err)
	}
	stderr := &limitedBuffer{}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("media: start ffmpeg %s: %w", bin, err)
	}
	return &ffmpegProc{
		role:   role,
		cmd:    cmd,
		stdin:  stdin,
		stdout: bufio.NewReaderSize(stdout, 64*1024),
		stderr: stderr,
	}, nil
}

type codedFrame struct {
	header   []byte
	data     []byte
	keyFrame bool
}

func readFLVPacket(r io.Reader, includeHeader bool) (codedFrame, error) {
	var headerBuf bytes.Buffer
	var frameBuf bytes.Buffer
	if includeHeader {
		hdr := make([]byte, flvHeaderSize)
		if _, err := io.ReadFull(r, hdr); err != nil {
			return codedFrame{}, err
		}
		headerBuf.Write(hdr)
		frameBuf.Write(hdr)
	}

	var tagHdr [flvTagHeaderSize]byte
	var prev [flvPrevTagSize]byte
	for {
		if _, err := io.ReadFull(r, tagHdr[:]); err != nil {
			return codedFrame{}, err
		}
		tagType := tagHdr[0]
		tagSize := int(tagHdr[1])<<16 | int(tagHdr[2])<<8 | int(tagHdr[3])
		payload := make([]byte, tagSize)
		if _, err := io.ReadFull(r, payload); err != nil {
			return codedFrame{}, err
		}
		if _, err := io.ReadFull(r, prev[:]); err != nil {
			return codedFrame{}, err
		}

		frameBuf.Write(tagHdr[:])
		frameBuf.Write(payload)
		frameBuf.Write(prev[:])

		// FLV video tag (9) with AVC packet type 1 is an actual coded NALU frame.
		if tagType == flvTagTypeVideo && len(payload) >= 2 && payload[1] == 1 {
			return codedFrame{
				header:   bytes.Clone(headerBuf.Bytes()),
				data:     frameBuf.Bytes(),
				keyFrame: (payload[0] >> 4) == 1,
			}, nil
		}
		if includeHeader {
			headerBuf.Write(tagHdr[:])
			headerBuf.Write(payload)
			headerBuf.Write(prev[:])
		}
	}
}

func readIVFPacket(r io.Reader, includeHeader bool) (codedFrame, error) {
	var header []byte
	var buf bytes.Buffer
	if includeHeader {
		hdr := make([]byte, ivfHeaderSize)
		if _, err := io.ReadFull(r, hdr); err != nil {
			return codedFrame{}, err
		}
		header = hdr
		buf.Write(hdr)
	}

	var frameHdr [ivfFrameHeaderSize]byte
	if _, err := io.ReadFull(r, frameHdr[:]); err != nil {
		return codedFrame{}, err
	}
	frameSize := binary.LittleEndian.Uint32(frameHdr[0:4])
	payload := make([]byte, frameSize)
	if _, err := io.ReadFull(r, payload); err != nil {
		return codedFrame{}, err
	}

	buf.Write(frameHdr[:])
	buf.Write(payload)
	keyFrame := len(payload) > 0 && (payload[0]&1) == 0
	return codedFrame{header: header, data: buf.Bytes(), keyFrame: keyFrame}, nil
}
