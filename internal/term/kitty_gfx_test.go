package term_test

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/term"
)

func TestRendererInlineCompressedSingleChunkWithSyncOutput(t *testing.T) {
	var out bytes.Buffer
	r := term.NewRenderer(&out)
	t.Cleanup(func() { _ = r.Close() })

	width, height := 4, 3
	rgba := make([]byte, width*height*4)
	for i := 0; i < len(rgba); i += 4 {
		rgba[i] = 200
		rgba[i+1] = 40
		rgba[i+2] = 80
		rgba[i+3] = 255
	}

	if err := r.RenderRGBA(width, height, rgba); err != nil {
		t.Fatalf("RenderRGBA() error = %v", err)
	}

	raw := out.String()
	if !strings.HasPrefix(raw, "\x1b[?2026h") || !strings.HasSuffix(raw, "\x1b[?2026l") {
		t.Fatalf("output missing synchronized output wrapper: %q", raw)
	}

	params, decoded := parseKittyGraphicsFrame(t, raw)
	if params["a"] != "T" || params["f"] != "32" || params["t"] != "d" || params["o"] != "z" || params["q"] != "2" {
		t.Fatalf("unexpected Kitty control params: %v", params)
	}
	if params["s"] != strconv.Itoa(width) || params["v"] != strconv.Itoa(height) {
		t.Fatalf("Kitty dimensions = %sx%s, want %dx%d", params["s"], params["v"], width, height)
	}
	if !bytes.Equal(decoded, rgba) {
		t.Fatalf("decoded RGBA mismatch: got %d bytes, want %d bytes", len(decoded), len(rgba))
	}
}

func TestRendererChunksLargePayloadAt4096Bytes(t *testing.T) {
	var out bytes.Buffer
	r := term.NewRenderer(&out)
	t.Cleanup(func() { _ = r.Close() })

	// Incompressible pattern ensures zlib+base64 exceeds 4096 bytes and spans multiple chunks.
	width, height := 128, 64
	rgba := make([]byte, width*height*4)
	var x uint32 = 0x12345678
	for i := range rgba {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		rgba[i] = byte(x)
	}

	if err := r.RenderRGBA(width, height, rgba); err != nil {
		t.Fatalf("RenderRGBA() error = %v", err)
	}

	chunks := extractKittyAPCs(t, out.String())
	if len(chunks) < 2 {
		t.Fatalf("expected multi-chunk Kitty output, got %d chunk(s)", len(chunks))
	}
	for i, ch := range chunks {
		if len(ch.payload) > 4096 {
			t.Fatalf("chunk %d payload len = %d, exceeds 4096", i, len(ch.payload))
		}
		if i < len(chunks)-1 {
			if len(ch.payload)%4 != 0 {
				t.Fatalf("non-final chunk %d len = %d, must be multiple of 4", i, len(ch.payload))
			}
			if ch.params["m"] != "1" {
				t.Fatalf("non-final chunk %d m=%q, want 1", i, ch.params["m"])
			}
		} else if ch.params["m"] != "0" {
			t.Fatalf("final chunk %d m=%q, want 0", i, ch.params["m"])
		}
	}

	_, decoded := parseKittyGraphicsFrame(t, out.String())
	if !bytes.Equal(decoded, rgba) {
		t.Fatal("reconstructed multi-chunk RGBA pixels do not match input")
	}
}

func TestRendererValidation(t *testing.T) {
	var out bytes.Buffer
	r := term.NewRenderer(&out)

	if err := r.RenderRGBA(0, 10, nil); err == nil {
		t.Fatal("RenderRGBA(0, 10, nil) error = nil, want error")
	}
	if err := r.RenderRGBA(4, 4, make([]byte, 10)); err == nil {
		t.Fatal("RenderRGBA with short buffer error = nil, want error")
	}
}

func TestRendererSetOriginPositionsCursor(t *testing.T) {
	var out bytes.Buffer
	r := term.NewRenderer(&out)
	t.Cleanup(func() { _ = r.Close() })

	r.SetOrigin(3, 2)
	if err := r.RenderRGBA(2, 2, make([]byte, 16)); err != nil {
		t.Fatalf("RenderRGBA() error = %v", err)
	}
	if !strings.Contains(out.String(), "\x1b[?2026h\x1b[3;2H") {
		t.Fatalf("output = %q, want cursor origin 3;2 after sync begin", out.String())
	}
}

func TestRendererProbeSelectsSHMAndPreservesInterleavedInput(t *testing.T) {
	if _, err := os.Stat("/dev/shm"); err != nil {
		t.Skip("/dev/shm unavailable on this platform")
	}
	p := newProbePipes(t)

	var probedSHMPath string
	doneResponder := make(chan error, 1)
	go func() {
		defer close(doneResponder)
		path, err := respondSHMProbeWithEarlyInput(p.outR, p.inW)
		probedSHMPath = path
		doneResponder <- err
	}()

	r := term.NewRenderer(p.outW)
	r.SetProbeTimeout(200 * time.Millisecond)
	t.Cleanup(func() { _ = r.Close() })

	res, err := r.Probe(t.Context(), p.inR)
	if err != nil {
		t.Fatalf("Probe() error = %v", err)
	}
	if respErr := <-doneResponder; respErr != nil {
		t.Fatalf("virtual terminal responder error = %v", respErr)
	}
	if res.Mode != term.GraphicsModeSHM || r.Mode() != term.GraphicsModeSHM {
		t.Fatalf("Probe mode = %q (renderer %q), want %q", res.Mode, r.Mode(), term.GraphicsModeSHM)
	}
	gotBuf := make([]byte, len("hi\x1b[A!"))
	if _, err := io.ReadFull(res.Input, gotBuf); err != nil || string(gotBuf) != "hi\x1b[A!" {
		t.Fatalf("Input read = (%q, %v), want %q", string(gotBuf), err, "hi\x1b[A!")
	}
	if _, err := os.Stat(probedSHMPath); !os.IsNotExist(err) {
		t.Fatalf("probe shm %s not cleaned up after Probe(), err = %v", probedSHMPath, err)
	}
}

type probePipes struct {
	inR  io.Reader
	inW  io.Writer
	outR io.Reader
	outW io.Writer
}

func newProbePipes(t *testing.T) probePipes {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	t.Cleanup(func() {
		_ = inR.Close()
		_ = inW.Close()
		_ = outR.Close()
		_ = outW.Close()
	})
	return probePipes{inR: inR, inW: inW, outR: outR, outW: outW}
}

func respondSHMProbeWithEarlyInput(outR io.Reader, inW io.Writer) (string, error) {
	chunk, err := readSingleKittyAPC(outR)
	if err != nil {
		return "", err
	}
	if chunk.params["a"] != "q" || chunk.params["t"] != "s" {
		return "", io.ErrUnexpectedEOF
	}
	nameBytes, err := base64.StdEncoding.DecodeString(chunk.payload)
	if err != nil {
		return "", err
	}
	shmPath := filepath.Join("/dev/shm", strings.TrimPrefix(string(nameBytes), "/"))
	if data, err := os.ReadFile(shmPath); err != nil || len(data) != 4 {
		return shmPath, os.ErrNotExist
	}
	_, _ = inW.Write([]byte("hi\x1b[A\x1b_Gi=" + chunk.params["i"] + ";"))
	time.Sleep(5 * time.Millisecond)
	_, _ = inW.Write([]byte("OK\x1b\\!"))
	return shmPath, nil
}

func TestRendererProbeFallsBackFromSHMToFile(t *testing.T) {
	p := newProbePipes(t)

	var probedFilePath string
	doneResponder := make(chan error, 1)
	go func() {
		defer close(doneResponder)
		path, err := respondSHMFailThenFileOK(p.outR, p.inW)
		probedFilePath = path
		doneResponder <- err
	}()

	r := term.NewRenderer(p.outW)
	r.SetProbeTimeout(200 * time.Millisecond)
	t.Cleanup(func() { _ = r.Close() })

	res, err := r.Probe(t.Context(), p.inR)
	if err != nil {
		t.Fatalf("Probe() error = %v", err)
	}
	if respErr := <-doneResponder; respErr != nil {
		t.Fatalf("virtual terminal responder error = %v", respErr)
	}
	if res.Mode != term.GraphicsModeFile || r.Mode() != term.GraphicsModeFile {
		t.Fatalf("Probe mode = %q, want %q", res.Mode, term.GraphicsModeFile)
	}
	if _, err := os.Stat(probedFilePath); !os.IsNotExist(err) {
		t.Fatalf("probe temp file %s not cleaned up after Probe(), err = %v", probedFilePath, err)
	}
}

func respondSHMFailThenFileOK(outR io.Reader, inW io.Writer) (string, error) {
	for range 2 {
		chunk, err := readSingleKittyAPC(outR)
		if err != nil {
			return "", err
		}
		if chunk.params["t"] == "s" {
			_, _ = inW.Write([]byte("\x1b_Gi=" + chunk.params["i"] + ";ENOSYS\x1b\\"))
			continue
		}
		if chunk.params["t"] == "f" {
			pathBytes, err := base64.StdEncoding.DecodeString(chunk.payload)
			if err != nil {
				return "", err
			}
			p := string(pathBytes)
			if data, err := os.ReadFile(p); err != nil || len(data) != 4 {
				return p, os.ErrNotExist
			}
			_, _ = inW.Write([]byte("\x1b_Gi=" + chunk.params["i"] + ";OK\x1b\\"))
			return p, nil
		}
	}
	return "", io.ErrUnexpectedEOF
}

func TestRendererProbeFallsBackToInlineAndKeepsEarlyInputOnTimeout(t *testing.T) {
	t.Run("explicit errors", testProbeExplicitErrorsFallback)
	t.Run("timeout preserves typed keys", testProbeTimeoutPreservesTypedKeys)
	t.Run("nil reader", testProbeNilReaderFallback)
	t.Run("pipe timeout continuation preserves subsequent writes", testProbePipeTimeoutContinuation)
}

func testProbeExplicitErrorsFallback(t *testing.T) {
	p := newProbePipes(t)
	go func() {
		for range 2 {
			chunk, err := readSingleKittyAPC(p.outR)
			if err != nil {
				return
			}
			_, _ = p.inW.Write([]byte("\x1b_Gi=" + chunk.params["i"] + ";ENOSYS\x1b\\"))
		}
	}()
	r := term.NewRenderer(p.outW)
	r.SetProbeTimeout(200 * time.Millisecond)
	t.Cleanup(func() { _ = r.Close() })
	res, err := r.Probe(t.Context(), p.inR)
	if err != nil || res.Mode != term.GraphicsModeInline {
		t.Fatalf("Probe() = (%q, %v), want inline", res.Mode, err)
	}
}

func testProbeTimeoutPreservesTypedKeys(t *testing.T) {
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe() error = %v", err)
	}
	defer inR.Close()
	defer inW.Close()
	if _, err := inW.Write([]byte("q\x1b")); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	var out bytes.Buffer
	r := term.NewRenderer(&out)
	r.SetProbeTimeout(35 * time.Millisecond)
	t.Cleanup(func() { _ = r.Close() })
	res, err := r.Probe(t.Context(), inR)
	if err != nil || res.Mode != term.GraphicsModeInline {
		t.Fatalf("Probe() = (%q, %v), want inline", res.Mode, err)
	}
	gotBuf := make([]byte, 2)
	if _, err := io.ReadFull(res.Input, gotBuf); err != nil || string(gotBuf) != "q\x1b" {
		t.Fatalf("Input read = (%q, %v), want q\\x1b", string(gotBuf), err)
	}
}

func testProbeNilReaderFallback(t *testing.T) {
	var out bytes.Buffer
	res, err := term.NewRenderer(&out).Probe(t.Context(), nil)
	if err != nil || res.Mode != term.GraphicsModeInline {
		t.Fatalf("Probe(nil) = (%q, %v), want inline", res.Mode, err)
	}
}

func testProbePipeTimeoutContinuation(t *testing.T) {
	inR, inW := io.Pipe()
	defer inR.Close()
	defer inW.Close()
	var out bytes.Buffer
	r := term.NewRenderer(&out)
	r.SetProbeTimeout(25 * time.Millisecond)
	t.Cleanup(func() { _ = r.Close() })

	res, err := r.Probe(t.Context(), inR)
	if err != nil || res.Mode != term.GraphicsModeInline || res.Input == nil {
		t.Fatalf("Probe() = (%+v, %v), want inline with continuation reader", res, err)
	}
	go func() {
		_, _ = io.WriteString(inW, "hello-world")
		_ = inW.Close()
	}()
	got, err := io.ReadAll(res.Input)
	if err != nil || string(got) != "hello-world" {
		t.Fatalf("continuation read = (%q, %v), want hello-world", string(got), err)
	}
}

func TestRendererSHMModeStreamsViaRingPoolAndUnlinksOnClose(t *testing.T) {
	if _, err := os.Stat("/dev/shm"); err != nil {
		t.Skip("/dev/shm unavailable on this platform")
	}

	var out bytes.Buffer
	r := term.NewRenderer(&out)
	r.SetMode(term.GraphicsModeSHM)
	t.Cleanup(func() { _ = r.Close() })

	dims := [][2]int{{4, 3}, {4, 3}, {4, 3}, {4, 3}, {6, 4}, {2, 2}}
	var seenSHMNames []string
	var prevID string

	for i, d := range dims {
		out.Reset()
		rgba := makePatternRGBA(d[0], d[1], byte(i+1))
		if err := r.RenderRGBA(d[0], d[1], rgba); err != nil {
			t.Fatalf("frame %d RenderRGBA() error = %v", i, err)
		}
		shmName, nextID := verifyRenderedSHMFrame(t, out.String(), shmFrameCheck{
			idx: i, dims: d, rgba: rgba, prevID: prevID,
		})
		seenSHMNames = append(seenSHMNames, shmName)
		prevID = nextID
	}

	out.Reset()
	if err := r.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if !strings.Contains(out.String(), "\x1b_Ga=d,d=I,i="+prevID+",q=2\x1b\\") {
		t.Fatalf("Close() output = %q, want delete of active image id %s", out.String(), prevID)
	}
	for _, name := range seenSHMNames {
		shmPath := filepath.Join("/dev/shm", strings.TrimPrefix(name, "/"))
		if _, err := os.Stat(shmPath); !os.IsNotExist(err) {
			t.Fatalf("shm %s leaked after Close(), err = %v", shmPath, err)
		}
	}
}

type shmFrameCheck struct {
	idx    int
	dims   [2]int
	rgba   []byte
	prevID string
}

func verifyRenderedSHMFrame(t *testing.T, raw string, chk shmFrameCheck) (string, string) {
	t.Helper()
	if !strings.HasPrefix(raw, "\x1b[?2026h") || !strings.HasSuffix(raw, "\x1b[?2026l") {
		t.Fatalf("frame %d missing sync output wrapper: %q", chk.idx, raw)
	}
	chunks := extractKittyAPCs(t, raw)
	wantChunks := 2
	if chk.idx == 0 {
		wantChunks = 1
	}
	if len(chunks) != wantChunks {
		t.Fatalf("frame %d chunk count = %d, want %d", chk.idx, len(chunks), wantChunks)
	}
	tx := chunks[0]
	if tx.params["a"] != "T" || tx.params["t"] != "s" || tx.params["f"] != "32" || tx.params["p"] != "1" || tx.params["C"] != "1" || tx.params["q"] != "2" {
		t.Fatalf("frame %d unexpected params: %v", chk.idx, tx.params)
	}
	if tx.params["s"] != strconv.Itoa(chk.dims[0]) || tx.params["v"] != strconv.Itoa(chk.dims[1]) {
		t.Fatalf("frame %d dims = %sx%s, want %dx%d", chk.idx, tx.params["s"], tx.params["v"], chk.dims[0], chk.dims[1])
	}
	nameBytes, err := base64.StdEncoding.DecodeString(tx.payload)
	if err != nil {
		t.Fatalf("frame %d decode shm name: %v", chk.idx, err)
	}
	shmName := string(nameBytes)
	shmPath := filepath.Join("/dev/shm", strings.TrimPrefix(shmName, "/"))
	gotRGBA, err := os.ReadFile(shmPath)
	if err != nil || !bytes.Equal(gotRGBA, chk.rgba) {
		t.Fatalf("frame %d shm RGBA mismatch (err=%v)", chk.idx, err)
	}
	if chk.idx < 4 {
		_ = os.Remove(shmPath)
	}
	if chk.idx > 0 {
		del := chunks[1]
		if del.params["a"] != "d" || del.params["d"] != "I" || del.params["i"] != chk.prevID || tx.params["i"] == chk.prevID {
			t.Fatalf("frame %d delete/id mismatch: del=%v tx=%v prev=%s", chk.idx, del.params, tx.params, chk.prevID)
		}
	}
	return shmName, tx.params["i"]
}

func TestRendererFileModeStreamsViaTempFilesAndCleansUpOnClose(t *testing.T) {
	var out bytes.Buffer
	r := term.NewRenderer(&out)
	r.SetMode(term.GraphicsModeFile)
	t.Cleanup(func() { _ = r.Close() })

	var paths []string
	for i := range 6 {
		out.Reset()
		rgba := makePatternRGBA(4, 3, byte(10+i))
		if err := r.RenderRGBA(4, 3, rgba); err != nil {
			t.Fatalf("frame %d RenderRGBA() error = %v", i, err)
		}
		paths = append(paths, verifyRenderedTempFileFrame(t, out.String(), rgba))
	}

	if _, err := os.Stat(paths[0]); !os.IsNotExist(err) {
		t.Fatalf("oldest temp file %s was not evicted during ring rotation", paths[0])
	}
	if err := r.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	for _, p := range paths {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("temp file %s leaked after Close(), err = %v", p, err)
		}
	}
	if tempDir := filepath.Dir(paths[len(paths)-1]); func() bool { _, err := os.Stat(tempDir); return !os.IsNotExist(err) }() {
		t.Fatalf("temp dir %s leaked after Close()", tempDir)
	}
}

func verifyRenderedTempFileFrame(t *testing.T, raw string, wantRGBA []byte) string {
	t.Helper()
	if !strings.HasPrefix(raw, "\x1b[?2026h") || !strings.HasSuffix(raw, "\x1b[?2026l") {
		t.Fatalf("missing sync output wrapper")
	}
	tx := extractKittyAPCs(t, raw)[0]
	if tx.params["a"] != "T" || tx.params["t"] != "f" || tx.params["f"] != "32" {
		t.Fatalf("unexpected params: %v", tx.params)
	}
	pathBytes, err := base64.StdEncoding.DecodeString(tx.payload)
	if err != nil {
		t.Fatalf("decode temp path: %v", err)
	}
	filePath := string(pathBytes)
	got, err := os.ReadFile(filePath)
	if err != nil || !bytes.Equal(got, wantRGBA) {
		t.Fatalf("temp file %s RGBA mismatch (err=%v)", filePath, err)
	}
	return filePath
}

func TestRendererInlineModeAlternatesImageIDsAndCleansPreviousOnResize(t *testing.T) {
	var out bytes.Buffer
	r := term.NewRenderer(&out)
	t.Cleanup(func() { _ = r.Close() })

	if err := r.RenderRGBA(4, 3, makePatternRGBA(4, 3, 1)); err != nil {
		t.Fatalf("frame 1 RenderRGBA() error = %v", err)
	}
	frame1Chunks := extractKittyAPCs(t, out.String())
	if len(frame1Chunks) != 1 || frame1Chunks[0].params["i"] == "" {
		t.Fatalf("frame 1 chunks = %+v, want single chunk with image id", frame1Chunks)
	}
	id1 := frame1Chunks[0].params["i"]

	r.SetCursorRestore(func() string { return "\x1b[2;14H\x1b[?25h" })
	out.Reset()
	if err := r.RenderRGBA(2, 2, makePatternRGBA(2, 2, 2)); err != nil {
		t.Fatalf("frame 2 RenderRGBA() error = %v", err)
	}
	frame2Raw := out.String()
	if !strings.HasPrefix(frame2Raw, "\x1b[?2026h") || !strings.HasSuffix(frame2Raw, "\x1b[2;14H\x1b[?25h\x1b[?2026l") {
		t.Fatalf("frame 2 missing sync output wrapper or cursor restore: %q", frame2Raw)
	}
	frame2Chunks := extractKittyAPCs(t, frame2Raw)
	if len(frame2Chunks) != 2 {
		t.Fatalf("frame 2 chunks = %d, want 2", len(frame2Chunks))
	}
	if frame2Chunks[0].params["i"] == "" || frame2Chunks[0].params["i"] == id1 {
		t.Fatalf("frame 2 tx id = %q, want distinct from frame 1 id %q", frame2Chunks[0].params["i"], id1)
	}
	if frame2Chunks[1].params["a"] != "d" || frame2Chunks[1].params["d"] != "I" || frame2Chunks[1].params["i"] != id1 {
		t.Fatalf("frame 2 delete = %v, want a=d,d=I,i=%s", frame2Chunks[1].params, id1)
	}
}

func makePatternRGBA(width, height int, seed byte) []byte {
	rgba := make([]byte, width*height*4)
	for i := 0; i < len(rgba); i += 4 {
		rgba[i] = seed + byte(i)
		rgba[i+1] = seed * 2
		rgba[i+2] = 255 - seed
		rgba[i+3] = 255
	}
	return rgba
}

func readSingleKittyAPC(r io.Reader) (kittyChunk, error) {
	var buf bytes.Buffer
	tmp := make([]byte, 256)
	for {
		n, err := r.Read(tmp)
		if n > 0 {
			buf.Write(tmp[:n])
			s := buf.String()
			if _, after, ok := strings.Cut(s, "\x1b_G"); ok {
				if body, _, ok := strings.Cut(after, "\x1b\\"); ok {
					ctrl, payload, _ := strings.Cut(body, ";")
					params := make(map[string]string)
					for kv := range strings.SplitSeq(ctrl, ",") {
						if k, v, ok := strings.Cut(kv, "="); ok {
							params[k] = v
						}
					}
					return kittyChunk{params: params, payload: payload}, nil
				}
			}
		}
		if err != nil {
			return kittyChunk{}, err
		}
	}
}

type kittyChunk struct {
	params  map[string]string
	payload string
}

func extractKittyAPCs(t *testing.T, stream string) []kittyChunk {
	t.Helper()
	var chunks []kittyChunk
	rest := stream
	for {
		_, after, ok := strings.Cut(rest, "\x1b_G")
		if !ok {
			break
		}
		body, tail, ok := strings.Cut(after, "\x1b\\")
		if !ok {
			t.Fatalf("unterminated Kitty APC sequence")
		}
		rest = tail

		ctrl, payload, _ := strings.Cut(body, ";")
		params := make(map[string]string)
		for kv := range strings.SplitSeq(ctrl, ",") {
			k, v, ok := strings.Cut(kv, "=")
			if ok {
				params[k] = v
			}
		}
		chunks = append(chunks, kittyChunk{params: params, payload: payload})
	}
	return chunks
}

func parseKittyGraphicsFrame(t *testing.T, stream string) (map[string]string, []byte) {
	t.Helper()
	chunks := extractKittyAPCs(t, stream)
	if len(chunks) == 0 {
		t.Fatalf("no Kitty APC sequences found in %q", stream)
	}

	var b64 strings.Builder
	for _, ch := range chunks {
		b64.WriteString(ch.payload)
	}
	compressed, err := base64.StdEncoding.DecodeString(b64.String())
	if err != nil {
		t.Fatalf("base64 decode error = %v", err)
	}
	zr, err := zlib.NewReader(bytes.NewReader(compressed))
	if err != nil {
		t.Fatalf("zlib.NewReader error = %v", err)
	}
	defer zr.Close()

	raw, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("zlib read error = %v", err)
	}
	return chunks[0].params, raw
}

func TestRendererProbeParsesOSC10AndOSC11Colors(t *testing.T) {
	p := newProbePipes(t)

	doneResponder := make(chan error, 1)
	go func() {
		defer close(doneResponder)
		chunk, err := readSingleKittyAPC(p.outR)
		if err != nil {
			doneResponder <- err
			return
		}
		_, _ = p.inW.Write([]byte("a\x1b]10;rgb:2020/2121/"))
		time.Sleep(5 * time.Millisecond)
		_, _ = p.inW.Write([]byte("2424\x1b\\\x1b]11;rgb:f7f7/f8f8/fafa\x07\x1b_Gi=" + chunk.params["i"] + ";OK\x1b\\b"))
		doneResponder <- nil
	}()

	r := term.NewRenderer(p.outW)
	r.SetProbeTimeout(200 * time.Millisecond)
	t.Cleanup(func() { _ = r.Close() })

	res, err := r.Probe(t.Context(), p.inR)
	if err != nil {
		t.Fatalf("Probe() error = %v", err)
	}
	if respErr := <-doneResponder; respErr != nil {
		t.Fatalf("responder error = %v", respErr)
	}
	wantFG := term.RGB{R: 0x20, G: 0x21, B: 0x24}
	wantBG := term.RGB{R: 0xf7, G: 0xf8, B: 0xfa}
	if !res.Colors.HasFG || res.Colors.FG != wantFG {
		t.Fatalf("Colors.FG = (%+v, %v), want (%+v, true)", res.Colors.FG, res.Colors.HasFG, wantFG)
	}
	if !res.Colors.HasBG || res.Colors.BG != wantBG {
		t.Fatalf("Colors.BG = (%+v, %v), want (%+v, true)", res.Colors.BG, res.Colors.HasBG, wantBG)
	}
	gotBuf := make([]byte, 2)
	if _, err := io.ReadFull(res.Input, gotBuf); err != nil || string(gotBuf) != "ab" {
		t.Fatalf("Input read = (%q, %v), want %q", string(gotBuf), err, "ab")
	}
}
