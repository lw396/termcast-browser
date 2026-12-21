package term

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

type InteractiveProbeResult struct {
	Interactive bool
	Mode        GraphicsMode
}

func ProbeInteractiveGraphics(ctx context.Context, in io.Reader, out io.Writer) (InteractiveProbeResult, error) {
	if !isTerminalReader(in) || !IsTerminalWriter(out) {
		return InteractiveProbeResult{}, nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, interactiveProbeTimeout)
	defer cancel()

	renderer := NewRenderer(out)
	res, err := renderer.Probe(probeCtx, in)
	if err != nil {
		return InteractiveProbeResult{Interactive: true}, err
	}
	return InteractiveProbeResult{Interactive: true, Mode: res.Mode}, nil
}

type ProbeResult struct {
	Mode   GraphicsMode
	Colors TerminalColors
	Input  io.Reader
}

const (
	oscPrefix               = "\x1b]"
	ansiST                  = "\x1b\\"
	oscColorQuerySeq        = "\x1b]10;?\x1b\\\x1b]11;?\x1b\\"
	defaultProbeTimeout     = 150 * time.Millisecond
	interactiveProbeTimeout = 500 * time.Millisecond
	probeQueryIDSHM         = 31
	probeQueryIDFile        = 32
	maxProbeAPCLen          = 4096
)

var errProbeTimeout = errors.New("term: probe timed out")

type kittyProbeSpec struct {
	queryID          int
	medium           string
	target           string
	includeOSCColors bool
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
		Mode:   mode,
		Colors: scanner.colors,
		Input:  pr.continuation(scanner.drain()),
	}, nil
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

func (r *Renderer) probeSHMLocked(ctx context.Context, pr *probeReader, scanner *probeScanner) bool {
	buf, err := NewSHMBuffer(nextProbeSHMName(), 4)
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
	stIdx := bytes.Index(data, []byte(ansiST))
	if belIdx < 0 && stIdx < 0 {
		return -1, 0
	}
	if belIdx >= 0 && (stIdx < 0 || belIdx < stIdx) {
		return belIdx, 1
	}
	return stIdx, len(ansiST)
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

func (p *probeReader) continuation(prefetched []byte) io.Reader {
	if p.pendingCh == nil && len(prefetched) == 0 {
		return p.in
	}
	return &continuationReader{
		pendingCh: p.pendingCh,
		buf:       prefetched,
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
