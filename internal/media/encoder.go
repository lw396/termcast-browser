package media

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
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
	Quality     QualityPreset
	FFmpegBin   string
	HWAccel     HWAccelMode
}

type Encoder interface {
	Encode(frame *Frame) (*EncodedPacket, error)
	Close() error
}

type KeyFrameRequester interface {
	RequestKeyFrame()
}

type KeyFramePrewarmer interface {
	PrewarmKeyFrame()
}

type ActiveEncoderProvider interface {
	ActiveEncoder() string
}

type RestartCounter interface {
	RestartCount() uint64
}

type ffmpegProc struct {
	role   string
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
	stderr *limitedBuffer
}

func (p *ffmpegProc) stop() {
	if p == nil {
		return
	}
	_ = p.stdin.Close()
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	_ = p.cmd.Wait()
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
	mu                sync.Mutex
	probeMu           sync.Mutex
	closeCtx          context.Context
	closeCancel       context.CancelFunc
	cfg               EncoderConfig
	spec              codecSpec
	bin               string
	hwProbed          bool
	hwProbe           HWProbeResult
	hwFailed          bool
	swFailed          bool
	videoEncoder      string
	vaapiDevice       string
	usingHW           bool
	chromaPref        ChromaPreference
	profileCRF        int
	vbvBufMultiplier  float64
	width             int
	height            int
	activeBitrateKbps int
	proc              *ffmpegProc
	streamHeader      []byte
	framesEncoded     uint64
	forceKeyFrame     bool
	policyDirty       bool
	restarts          atomic.Uint64
	prewarming        atomic.Bool
	prewarmWg         sync.WaitGroup
	closed            bool
}

type resolvedEncoderConfig struct {
	cfg  EncoderConfig
	spec codecSpec
	bin  string
}

func resolveEncoderConfig(cfg EncoderConfig) (resolvedEncoderConfig, error) {
	cfg.Codec = cmp.Or(cfg.Codec, DefaultCodec)
	spec, err := lookupCodecSpec(cfg.Codec)
	if err != nil {
		return resolvedEncoderConfig{}, err
	}
	hwMode, err := ParseHWAccelMode(string(cfg.HWAccel))
	if err != nil {
		return resolvedEncoderConfig{}, err
	}
	quality, err := ParseQualityPreset(string(cfg.Quality))
	if err != nil {
		return resolvedEncoderConfig{}, err
	}
	bin, err := resolveFFmpegBinary(cfg.FFmpegBin)
	if err != nil {
		return resolvedEncoderConfig{}, err
	}
	cfg.HWAccel = hwMode
	cfg.Quality = quality
	cfg.FPS = cmp.Or(cfg.FPS, defaultEncodeFPS)
	cfg.BitrateKbps = cmp.Or(cfg.BitrateKbps, defaultBitrateKbps)
	return resolvedEncoderConfig{cfg: cfg, spec: spec, bin: bin}, nil
}

func NewFFmpegEncoder(cfg EncoderConfig) (*FFmpegEncoder, error) {
	resolved, err := resolveEncoderConfig(cfg)
	if err != nil {
		return nil, err
	}

	closeCtx, closeCancel := context.WithCancel(context.Background())
	enc := &FFmpegEncoder{
		closeCtx:    closeCtx,
		closeCancel: closeCancel,
		cfg:         resolved.cfg,
		spec:        resolved.spec,
		bin:         resolved.bin,
	}
	if resolved.cfg.Quality == QualityAuto {
		enc.chromaPref = ChromaPref420
		enc.profileCRF = 24
		enc.vbvBufMultiplier = 1.0
	}
	if ShouldProbeHardware(resolved.cfg.Codec, resolved.cfg.HWAccel, resolved.cfg.Quality) {
		enc.hwProbe = ProbeHardwareEncoder(closeCtx, HWProbeOptions{FFmpegBin: resolved.bin, Codec: resolved.cfg.Codec})
		enc.hwProbed = true
	}
	enc.applySelectionLocked()
	enc.policyDirty = false

	if resolved.cfg.Width > 0 && resolved.cfg.Height > 0 {
		w, h := enc.targetDimsLocked(resolved.cfg.Width, resolved.cfg.Height)
		if err := enc.startWithFallbackLocked(w, h); err != nil {
			closeCancel()
			return nil, err
		}
	}
	return enc, nil
}

func (e *FFmpegEncoder) targetDimsLocked(width, height int) (int, int) {
	if e.videoEncoder == swEncoderH264 && !e.useSoftware420Locked() {
		return max(width, 2), max(height, 2)
	}
	return normalizeEvenDims(width, height)
}

func (e *FFmpegEncoder) ActiveEncoder() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.videoEncoder
}

func (e *FFmpegEncoder) RestartCount() uint64 {
	return e.restarts.Load()
}

func (e *FFmpegEncoder) Encode(frame *Frame) (*EncodedPacket, error) {
	if frame == nil {
		return nil, errors.New("media: nil frame")
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	if e.closed {
		return nil, errEncoderClosed
	}

	wantW, wantH := e.targetDimsLocked(frame.Width, frame.Height)
	needFreshKey := e.forceKeyFrame && e.framesEncoded > 0
	needsRestart := e.proc == nil || e.width != wantW || e.height != wantH ||
		needFreshKey || e.cfg.BitrateKbps != e.activeBitrateKbps || e.policyDirty
	if needsRestart {
		if err := e.startWithFallbackLocked(wantW, wantH); err != nil {
			return nil, err
		}
		e.forceKeyFrame = false
		e.policyDirty = false
	} else {
		e.forceKeyFrame = false
	}

	rawRGBA, err := packEvenRGBA(frame, e.width, e.height)
	if err != nil {
		return nil, err
	}

	coded, err := e.encodeRawFrameLocked(frame, rawRGBA)
	if err != nil {
		return nil, err
	}
	return &EncodedPacket{
		Codec:     e.cfg.Codec,
		Data:      coded.data,
		Timestamp: frame.Timestamp,
		KeyFrame:  coded.keyFrame,
	}, nil
}

func (e *FFmpegEncoder) encodeRawFrameLocked(frame *Frame, rawRGBA []byte) (codedFrame, error) {
	coded, err := e.writeAndReadFrameLocked(rawRGBA)
	if err == nil {
		return coded, nil
	}
	e.resetProcLocked()
	fallbackRGBA, fbErr := e.fallbackAfterEncodeErrorLocked(frame, err)
	if fbErr != nil {
		return codedFrame{}, fbErr
	}
	coded, err = e.writeAndReadFrameLocked(fallbackRGBA)
	if err != nil {
		e.resetProcLocked()
	}
	return coded, err
}

func (e *FFmpegEncoder) resetProcLocked() {
	if e.proc != nil {
		e.proc.stop()
		e.proc = nil
	}
	e.streamHeader = nil
}

func (e *FFmpegEncoder) writeAndReadFrameLocked(rawRGBA []byte) (codedFrame, error) {
	if _, err := e.proc.stdin.Write(rawRGBA); err != nil {
		return codedFrame{}, e.proc.wrapError("write raw frame", err)
	}
	coded, err := e.readEncodedFrameLocked()
	if err != nil {
		return codedFrame{}, e.proc.wrapError("read encoded packet", err)
	}
	e.framesEncoded++
	return coded, nil
}

func (e *FFmpegEncoder) startWithFallbackLocked(width, height int) error {
	err := e.startLocked(width, height)
	if err == nil || !e.usingHW {
		return err
	}
	e.hwFailed = true
	e.usingHW = false
	e.videoEncoder = e.spec.softwareEncoder
	e.vaapiDevice = ""
	return e.startLocked(width, height)
}

func (e *FFmpegEncoder) RequestKeyFrame() {
	e.mu.Lock()
	e.forceKeyFrame = true
	e.mu.Unlock()
}

func (e *FFmpegEncoder) PrewarmKeyFrame() {
	if !e.prewarming.CompareAndSwap(false, true) {
		return
	}
	e.mu.Lock()
	if e.closed || e.framesEncoded == 0 || e.width <= 0 || e.height <= 0 {
		e.mu.Unlock()
		e.prewarming.Store(false)
		return
	}
	e.prewarmWg.Add(1)
	e.mu.Unlock()

	go func() {
		defer e.prewarmWg.Done()
		defer e.prewarming.Store(false)
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.closed || e.framesEncoded == 0 || e.width <= 0 || e.height <= 0 {
			return
		}
		if err := e.startWithFallbackLocked(e.width, e.height); err == nil {
			e.forceKeyFrame = false
			e.policyDirty = false
		}
	}()
}

func (e *FFmpegEncoder) SetBitrate(kbps int) {
	if kbps <= 0 {
		return
	}
	e.mu.Lock()
	e.cfg.BitrateKbps = kbps
	e.mu.Unlock()
}

func (e *FFmpegEncoder) BitrateKbps() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cfg.BitrateKbps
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
	cancel := e.closeCancel
	e.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	proc.stop()
	e.prewarmWg.Wait()
	return nil
}

func (e *FFmpegEncoder) startLocked(width, height int) error {
	if e.proc != nil {
		e.proc.stop()
		e.proc = nil
	}

	args := buildVideoEncoderArgs(videoArgsSpec{
		encoder:          e.videoEncoder,
		vaapiDevice:      e.vaapiDevice,
		width:            width,
		height:           height,
		fps:              e.cfg.FPS,
		bitrateKbps:      e.cfg.BitrateKbps,
		crf:              e.profileCRF,
		vbvBufMultiplier: e.vbvBufMultiplier,
		prefer420:        e.useSoftware420Locked(),
		container:        e.spec.container,
	})
	proc, err := startFFmpegProc("encoder", e.bin, args)
	if err != nil {
		return err
	}

	e.proc = proc
	e.width = width
	e.height = height
	e.activeBitrateKbps = e.cfg.BitrateKbps
	e.streamHeader = nil
	e.framesEncoded = 0
	e.restarts.Add(1)
	return nil
}

func (e *FFmpegEncoder) readEncodedFrameLocked() (codedFrame, error) {
	needHeader := len(e.streamHeader) == 0

	coded, err := e.spec.readPacket(e.proc.stdout, needHeader)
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

func startFFmpegProc(role, bin string, args []string) (*ffmpegProc, error) {
	return startFFmpegProcCtx(context.Background(), role, bin, args)
}

func startFFmpegProcCtx(ctx context.Context, role, bin string, args []string) (*ffmpegProc, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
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
