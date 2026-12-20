package term

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type GraphicsMode string

const (
	GraphicsModeInline GraphicsMode = "inline"
	GraphicsModeFile   GraphicsMode = "file"
	GraphicsModeSHM    GraphicsMode = "shm"
)

type ProbeResult struct {
	Mode       GraphicsMode
	Colors     TerminalColors
	Prefetched []byte
	Input      io.Reader
}

const (
	syncOutputBegin      = "\x1b[?2026h"
	syncOutputEnd        = "\x1b[?2026l"
	kittyAPCPrefix       = "\x1b_G"
	kittyAPCSuffix       = "\x1b\\"
	oscPrefix            = "\x1b]"
	oscColorQuerySeq     = "\x1b]10;?\x1b\\\x1b]11;?\x1b\\"
	kittyClearAll        = "\x1b_Ga=d,d=a,q=2\x1b\\"
	kittyChunkLimit      = 4096
	defaultProbeTimeout  = 150 * time.Millisecond
	probePollStep        = 5 * time.Millisecond
	probeQueryIDSHM      = 31
	probeQueryIDFile     = 32
	maxProbeAPCLen       = 4096
	defaultTempFileSlots = 4
	defaultSHMSlots      = 4
)

var (
	errProbeTimeout   = errors.New("term: probe timed out")
	ErrSHMUnsupported = errors.New("term: POSIX shared memory requires /dev/shm (Linux) when built with CGO_ENABLED=0")
	globalSHMSeq      atomic.Uint64
)

type frameSpec struct {
	imageID int
	width   int
	height  int
	rgba    []byte
}

type Renderer struct {
	mu            sync.Mutex
	out           io.Writer
	mode          GraphicsMode
	probeTimeout  time.Duration
	originRow     int
	originCol     int
	activeImageID int
	nextImageID   int
	shmPool       *SHMPool
	tempDir       string
	tempFiles     [defaultTempFileSlots]string
	tempCursor    int
	tempSeq       uint64
	zlibBuf       bytes.Buffer
	frameBuf      bytes.Buffer
	closed        bool
}

func NewRenderer(out io.Writer) *Renderer {
	return &Renderer{
		out:          out,
		mode:         GraphicsModeInline,
		probeTimeout: defaultProbeTimeout,
		originRow:    1,
		originCol:    1,
		nextImageID:  1,
	}
}

func (r *Renderer) Mode() GraphicsMode {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.mode
}

func (r *Renderer) SetMode(mode GraphicsMode) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch mode {
	case GraphicsModeSHM, GraphicsModeFile, GraphicsModeInline:
		r.mode = mode
	default:
		r.mode = GraphicsModeInline
	}
}

func (r *Renderer) SetOrigin(row, col int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.originRow = max(1, row)
	r.originCol = max(1, col)
}

func (r *Renderer) SetProbeTimeout(timeout time.Duration) {
	if timeout <= 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.probeTimeout = timeout
}

func (r *Renderer) Probe(ctx context.Context, in io.Reader) (ProbeResult, error) {
	if r.out == nil {
		return ProbeResult{}, errors.New("term: renderer output is nil")
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if in == nil {
		r.mode = GraphicsModeInline
		return ProbeResult{Mode: GraphicsModeInline}, nil
	}

	pr, cleanup := openProbeReader(in)
	defer cleanup()

	scanner := &probeScanner{}
	mode := r.detectModeLocked(ctx, pr, scanner)
	r.mode = mode
	return ProbeResult{
		Mode:       mode,
		Colors:     scanner.colors,
		Prefetched: scanner.drain(),
		Input:      pr.continuation(),
	}, nil
}

func (r *Renderer) RenderRGBA(width, height int, rgba []byte) error {
	if r.out == nil {
		return errors.New("term: renderer output is nil")
	}
	if width <= 0 || height <= 0 {
		return fmt.Errorf("term: invalid image dimensions %dx%d", width, height)
	}
	expected := width * height * 4
	if len(rgba) != expected {
		return fmt.Errorf("term: rgba length %d does not match %dx%d (%d)", len(rgba), width, height, expected)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed {
		return errors.New("term: renderer is closed")
	}

	frame := frameSpec{
		imageID: r.nextImageID,
		width:   width,
		height:  height,
		rgba:    rgba,
	}
	prevID := r.activeImageID

	r.frameBuf.Reset()
	r.frameBuf.WriteString(syncOutputBegin)
	fmt.Fprintf(&r.frameBuf, "\x1b[%d;%dH", r.originRow, r.originCol)
	if err := r.encodeFrameLocked(frame); err != nil {
		return err
	}
	if prevID != 0 {
		fmt.Fprintf(&r.frameBuf, "%sa=d,d=I,i=%d,q=2%s", kittyAPCPrefix, prevID, kittyAPCSuffix)
	}
	r.frameBuf.WriteString(syncOutputEnd)

	if _, err := r.out.Write(r.frameBuf.Bytes()); err != nil {
		return err
	}
	r.activeImageID = frame.imageID
	r.nextImageID = alternateImageID(frame.imageID)
	return nil
}

func (r *Renderer) Clear() error {
	if r.out == nil {
		return errors.New("term: renderer output is nil")
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	var buf bytes.Buffer
	buf.WriteString(syncOutputBegin)
	buf.WriteString(kittyClearAll)
	if r.activeImageID != 0 {
		fmt.Fprintf(&buf, "%sa=d,d=I,i=%d,q=2%s", kittyAPCPrefix, r.activeImageID, kittyAPCSuffix)
		r.activeImageID = 0
	}
	buf.WriteString(syncOutputEnd)
	_, err := r.out.Write(buf.Bytes())
	return err
}

func (r *Renderer) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	activeID := r.activeImageID
	r.activeImageID = 0
	pool := r.shmPool
	r.shmPool = nil
	tempDir := r.tempDir
	r.tempDir = ""
	out := r.out
	r.mu.Unlock()

	var errs []error
	if activeID != 0 && out != nil {
		seq := fmt.Sprintf("%s%sa=d,d=I,i=%d,q=2%s%s", syncOutputBegin, kittyAPCPrefix, activeID, kittyAPCSuffix, syncOutputEnd)
		if _, err := io.WriteString(out, seq); err != nil {
			errs = append(errs, err)
		}
	}
	if pool != nil {
		if err := pool.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if tempDir != "" {
		if err := os.RemoveAll(tempDir); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (r *Renderer) detectModeLocked(ctx context.Context, pr *probeReader, scanner *probeScanner) GraphicsMode {
	if r.probeSHMLocked(ctx, pr, scanner) {
		return GraphicsModeSHM
	}
	if ctx.Err() != nil {
		return GraphicsModeInline
	}
	if r.probeFileLocked(ctx, pr, scanner) {
		return GraphicsModeFile
	}
	return GraphicsModeInline
}

type kittyProbeSpec struct {
	queryID          int
	medium           string
	target           string
	includeOSCColors bool
}

func (r *Renderer) probeSHMLocked(ctx context.Context, pr *probeReader, scanner *probeScanner) bool {
	name := fmt.Sprintf("/tb-%d-q%d", os.Getpid(), globalSHMSeq.Add(1))
	buf, err := NewSHMBuffer(name, 4)
	if err != nil {
		return false
	}
	defer func() { _ = buf.Close() }()

	spec := kittyProbeSpec{
		queryID:          probeQueryIDSHM,
		medium:           "s",
		target:           buf.Name(),
		includeOSCColors: !scanner.colorsQueried,
	}
	scanner.colorsQueried = true
	if err := r.writeQueryLocked(spec); err != nil {
		return false
	}
	return scanner.awaitQuery(ctx, pr, probeQueryIDSHM, r.probeTimeout)
}

func (r *Renderer) probeFileLocked(ctx context.Context, pr *probeReader, scanner *probeScanner) bool {
	f, err := os.CreateTemp("", "tb-probe-*.rgba")
	if err != nil {
		return false
	}
	path := f.Name()
	defer func() { _ = os.Remove(path) }()

	if _, err := f.Write(make([]byte, 4)); err != nil {
		_ = f.Close()
		return false
	}
	if err := f.Close(); err != nil {
		return false
	}

	spec := kittyProbeSpec{
		queryID:          probeQueryIDFile,
		medium:           "f",
		target:           path,
		includeOSCColors: !scanner.colorsQueried,
	}
	scanner.colorsQueried = true
	if err := r.writeQueryLocked(spec); err != nil {
		return false
	}
	return scanner.awaitQuery(ctx, pr, probeQueryIDFile, r.probeTimeout)
}

func (r *Renderer) writeQueryLocked(spec kittyProbeSpec) error {
	encoded := base64.StdEncoding.EncodeToString([]byte(spec.target))
	prefix := ""
	if spec.includeOSCColors {
		prefix = oscColorQuerySeq
	}
	seq := fmt.Sprintf("%s%sa=q,i=%d,f=32,s=1,v=1,t=%s;%s%s", prefix, kittyAPCPrefix, spec.queryID, spec.medium, encoded, kittyAPCSuffix)
	_, err := io.WriteString(r.out, seq)
	return err
}

func (r *Renderer) encodeFrameLocked(frame frameSpec) error {
	if r.mode == GraphicsModeSHM {
		if err := r.writeSHMFrameLocked(frame); err == nil {
			return nil
		}
		r.mode = GraphicsModeFile
	}
	if r.mode == GraphicsModeFile {
		if err := r.writeFileFrameLocked(frame); err == nil {
			return nil
		}
		r.mode = GraphicsModeInline
	}
	return r.writeInlineFrameLocked(frame)
}

func (r *Renderer) writeSHMFrameLocked(frame frameSpec) error {
	if r.shmPool == nil {
		pool, err := NewSHMPool(defaultSHMSlots, len(frame.rgba))
		if err != nil {
			return err
		}
		r.shmPool = pool
	}
	shmName, err := r.shmPool.WriteFrame(frame.rgba)
	if err != nil {
		return err
	}
	encodedName := base64.StdEncoding.EncodeToString([]byte(shmName))
	fmt.Fprintf(
		&r.frameBuf,
		"%sa=T,f=32,s=%d,v=%d,t=s,i=%d,p=1,C=1,q=2;%s%s",
		kittyAPCPrefix, frame.width, frame.height, frame.imageID, encodedName, kittyAPCSuffix,
	)
	return nil
}

func (r *Renderer) writeFileFrameLocked(frame frameSpec) error {
	if r.tempDir == "" {
		dir, err := os.MkdirTemp("", "termcast-kitty-*")
		if err != nil {
			return err
		}
		r.tempDir = dir
	}

	r.tempSeq++
	filePath := filepath.Join(r.tempDir, fmt.Sprintf("frame-%d.rgba", r.tempSeq))
	if err := os.WriteFile(filePath, frame.rgba, 0o600); err != nil {
		return err
	}

	slot := r.tempCursor
	r.tempCursor = (r.tempCursor + 1) % len(r.tempFiles)
	if oldPath := r.tempFiles[slot]; oldPath != "" {
		_ = os.Remove(oldPath)
	}
	r.tempFiles[slot] = filePath

	encodedPath := base64.StdEncoding.EncodeToString([]byte(filePath))
	fmt.Fprintf(
		&r.frameBuf,
		"%sa=T,f=32,s=%d,v=%d,t=f,i=%d,p=1,C=1,q=2;%s%s",
		kittyAPCPrefix, frame.width, frame.height, frame.imageID, encodedPath, kittyAPCSuffix,
	)
	return nil
}

func (r *Renderer) writeInlineFrameLocked(frame frameSpec) error {
	compressed, err := r.compressZlibLocked(frame.rgba)
	if err != nil {
		return fmt.Errorf("term: compress rgba frame: %w", err)
	}
	encoded := base64.StdEncoding.EncodeToString(compressed)
	r.writeInlineChunksLocked(frame, encoded)
	return nil
}

func (r *Renderer) compressZlibLocked(raw []byte) ([]byte, error) {
	r.zlibBuf.Reset()
	zw, err := zlib.NewWriterLevel(&r.zlibBuf, zlib.BestSpeed)
	if err != nil {
		return nil, err
	}
	if _, err := zw.Write(raw); err != nil {
		_ = zw.Close()
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return r.zlibBuf.Bytes(), nil
}

func (r *Renderer) writeInlineChunksLocked(frame frameSpec, encoded string) {
	total := len(encoded)
	for offset := 0; offset < total || (total == 0 && offset == 0); offset += kittyChunkLimit {
		end := min(offset+kittyChunkLimit, total)
		more := 0
		if end < total {
			more = 1
		}

		r.frameBuf.WriteString(kittyAPCPrefix)
		if offset == 0 {
			fmt.Fprintf(
				&r.frameBuf,
				"a=T,f=32,s=%d,v=%d,t=d,o=z,i=%d,p=1,C=1,q=2,m=%d;",
				frame.width, frame.height, frame.imageID, more,
			)
		} else {
			fmt.Fprintf(&r.frameBuf, "m=%d;", more)
		}
		r.frameBuf.WriteString(encoded[offset:end])
		r.frameBuf.WriteString(kittyAPCSuffix)

		if total == 0 {
			return
		}
	}
}

func alternateImageID(current int) int {
	if current == 1 {
		return 2
	}
	return 1
}

type probeScanner struct {
	pending       []byte
	prefetched    []byte
	colors        TerminalColors
	colorsQueried bool
}

type apcScanResult struct {
	matched bool
	ok      bool
	more    bool
}

func (s *probeScanner) awaitQuery(ctx context.Context, pr *probeReader, queryID int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	buf := make([]byte, 256)
	for {
		if matched, ok := s.consumeQuery(queryID); matched {
			return ok
		}
		if ctx.Err() != nil || time.Until(deadline) <= 0 {
			return false
		}
		n, err := pr.readUntil(ctx, deadline, buf)
		if n > 0 {
			s.pending = append(s.pending, buf[:n]...)
		}
		if err != nil {
			matched, ok := s.consumeQuery(queryID)
			return matched && ok
		}
	}
}

func (s *probeScanner) consumeQuery(queryID int) (bool, bool) {
	for len(s.pending) > 0 {
		idx, isOSC := nextProbeSequence(s.pending)
		if idx < 0 {
			safe := safeNonPrefixLen(s.pending)
			s.prefetched = append(s.prefetched, s.pending[:safe]...)
			s.pending = s.pending[safe:]
			return false, false
		}
		if idx > 0 {
			s.prefetched = append(s.prefetched, s.pending[:idx]...)
			s.pending = s.pending[idx:]
		}
		if isOSC {
			if !s.consumeOSCColor() {
				return false, false
			}
			continue
		}
		res := s.consumeKittyAPC(queryID)
		if res.matched {
			return true, res.ok
		}
		if !res.more {
			return false, false
		}
	}
	return false, false
}

func nextProbeSequence(data []byte) (int, bool) {
	apcIdx := bytes.Index(data, []byte(kittyAPCPrefix))
	oscIdx := bytes.Index(data, []byte(oscPrefix))
	if apcIdx < 0 && oscIdx < 0 {
		return -1, false
	}
	if oscIdx >= 0 && (apcIdx < 0 || oscIdx < apcIdx) {
		return oscIdx, true
	}
	return apcIdx, false
}

func (s *probeScanner) consumeOSCColor() bool {
	if len(s.pending) < 5 {
		cur := string(s.pending)
		if strings.HasPrefix("\x1b]10;", cur) || strings.HasPrefix("\x1b]11;", cur) {
			return false
		}
		s.prefetched = append(s.prefetched, s.pending[:2]...)
		s.pending = s.pending[2:]
		return true
	}

	code := 0
	if bytes.HasPrefix(s.pending, []byte("\x1b]10;")) {
		code = 10
	} else if bytes.HasPrefix(s.pending, []byte("\x1b]11;")) {
		code = 11
	}
	if code == 0 {
		s.prefetched = append(s.prefetched, s.pending[:2]...)
		s.pending = s.pending[2:]
		return true
	}

	endIdx, termLen := findOSCTerminator(s.pending[5:])
	if endIdx < 0 {
		if len(s.pending) > maxProbeAPCLen {
			s.prefetched = append(s.prefetched, s.pending...)
			s.pending = nil
		}
		return false
	}

	payload := string(s.pending[5 : 5+endIdx])
	s.pending = s.pending[5+endIdx+termLen:]
	if rgb, ok := ParseOSCColor(payload); ok {
		if code == 10 {
			s.colors.FG = rgb
			s.colors.HasFG = true
		} else {
			s.colors.BG = rgb
			s.colors.HasBG = true
		}
	}
	return true
}

func findOSCTerminator(data []byte) (int, int) {
	belIdx := bytes.IndexByte(data, 0x07)
	stIdx := bytes.Index(data, []byte(kittyAPCSuffix))
	if belIdx < 0 && stIdx < 0 {
		return -1, 0
	}
	if belIdx >= 0 && (stIdx < 0 || belIdx < stIdx) {
		return belIdx, 1
	}
	return stIdx, len(kittyAPCSuffix)
}

func (s *probeScanner) consumeKittyAPC(queryID int) apcScanResult {
	prefixLen := len(kittyAPCPrefix)
	suffix := []byte(kittyAPCSuffix)
	endIdx := bytes.Index(s.pending[prefixLen:], suffix)
	if endIdx < 0 {
		if len(s.pending) > maxProbeAPCLen {
			s.prefetched = append(s.prefetched, s.pending...)
			s.pending = nil
		}
		return apcScanResult{}
	}

	body := string(s.pending[prefixLen : prefixLen+endIdx])
	s.pending = s.pending[prefixLen+endIdx+len(suffix):]

	matched, ok := parseKittyQueryReply(body, queryID)
	if matched {
		return apcScanResult{matched: true, ok: ok}
	}
	return apcScanResult{more: true}
}

func (s *probeScanner) drain() []byte {
	if len(s.pending) > 0 {
		s.prefetched = append(s.prefetched, s.pending...)
		s.pending = nil
	}
	if len(s.prefetched) == 0 {
		return nil
	}
	out := bytes.Clone(s.prefetched)
	s.prefetched = nil
	return out
}

func safeNonPrefixLen(data []byte) int {
	n := len(data)
	if n >= 2 && data[n-2] == 0x1b && (data[n-1] == '_' || data[n-1] == ']') {
		return n - 2
	}
	if n >= 1 && data[n-1] == 0x1b {
		return n - 1
	}
	return n
}

func parseKittyQueryReply(body string, queryID int) (bool, bool) {
	ctrl, payload, ok := strings.Cut(body, ";")
	if !ok {
		return false, false
	}
	wantID := strconv.Itoa(queryID)
	for kv := range strings.SplitSeq(ctrl, ",") {
		k, v, found := strings.Cut(kv, "=")
		if found && k == "i" && v == wantID {
			return true, payload == "OK"
		}
	}
	return false, false
}

type readDeadlineSetter interface {
	SetReadDeadline(time.Time) error
}

type probeReadResult struct {
	data []byte
	err  error
}

type probeReader struct {
	in        io.Reader
	file      *os.File
	deadliner readDeadlineSetter
	pendingCh chan probeReadResult
}

func openProbeReader(in io.Reader) (*probeReader, func()) {
	pr := &probeReader{in: in}
	if f, ok := in.(*os.File); ok {
		pr.file = f
		pr.deadliner = f
		return pr, enterProbeTTY(f)
	}
	if d, ok := in.(readDeadlineSetter); ok {
		pr.deadliner = d
	}
	return pr, func() {}
}

func (p *probeReader) readUntil(ctx context.Context, deadline time.Time, buf []byte) (int, error) {
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if p.deadliner != nil {
		return p.readWithDeadlineSetter(ctx, deadline, buf)
	}
	return p.readFallback(ctx, deadline, buf)
}

func (p *probeReader) readWithDeadlineSetter(ctx context.Context, deadline time.Time, buf []byte) (int, error) {
	err := p.deadliner.SetReadDeadline(deadline)
	if errors.Is(err, os.ErrNoDeadline) && p.file != nil {
		return readNonblockFile(ctx, p.file, deadline, buf)
	}
	if err != nil {
		return p.readFallback(ctx, deadline, buf)
	}
	defer func() { _ = p.deadliner.SetReadDeadline(time.Time{}) }()

	stop := context.AfterFunc(ctx, func() {
		_ = p.deadliner.SetReadDeadline(time.Now())
	})
	defer stop()

	n, readErr := p.in.Read(buf)
	if n > 0 {
		return n, nil
	}
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if errors.Is(readErr, os.ErrDeadlineExceeded) {
		return 0, errProbeTimeout
	}
	return 0, readErr
}

func (p *probeReader) readFallback(ctx context.Context, deadline time.Time, buf []byte) (int, error) {
	if p.pendingCh == nil {
		ch := make(chan probeReadResult, 1)
		p.pendingCh = ch
		tmp := make([]byte, len(buf))
		go func() {
			n, err := p.in.Read(tmp)
			ch <- probeReadResult{data: bytes.Clone(tmp[:n]), err: err}
		}()
	}

	remaining := time.Until(deadline)
	if remaining <= 0 {
		return 0, errProbeTimeout
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()

	select {
	case res := <-p.pendingCh:
		p.pendingCh = nil
		n := copy(buf, res.data)
		return n, res.err
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-timer.C:
		return 0, errProbeTimeout
	}
}

func (p *probeReader) continuation() io.Reader {
	if p.pendingCh == nil {
		return p.in
	}
	return &continuationReader{
		pendingCh: p.pendingCh,
		in:        p.in,
	}
}

type continuationReader struct {
	pendingCh <-chan probeReadResult
	buf       []byte
	err       error
	in        io.Reader
}

func (r *continuationReader) Read(p []byte) (int, error) {
	if len(r.buf) > 0 {
		n := copy(p, r.buf)
		r.buf = r.buf[n:]
		if len(r.buf) == 0 && r.err != nil {
			err := r.err
			r.err = nil
			return n, err
		}
		return n, nil
	}
	if r.pendingCh != nil {
		res := <-r.pendingCh
		r.pendingCh = nil
		n := copy(p, res.data)
		if n < len(res.data) {
			r.buf = res.data[n:]
			r.err = res.err
			return n, nil
		}
		return n, res.err
	}
	return r.in.Read(p)
}

func waitProbePollTick(ctx context.Context, deadline time.Time) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return errProbeTimeout
	}
	timer := time.NewTimer(min(remaining, probePollStep))
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
