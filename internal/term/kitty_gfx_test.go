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

func TestRendererValidationAndClear(t *testing.T) {
	var out bytes.Buffer
	r := term.NewRenderer(&out)

	if err := r.RenderRGBA(0, 10, nil); err == nil {
		t.Fatal("RenderRGBA(0, 10, nil) error = nil, want error")
	}
	if err := r.RenderRGBA(4, 4, make([]byte, 10)); err == nil {
		t.Fatal("RenderRGBA with short buffer error = nil, want error")
	}
	if err := r.Clear(); err != nil {
		t.Fatalf("Clear() error = %v", err)
	}
	if !strings.Contains(out.String(), "\x1b_Ga=d,d=a") {
		t.Fatalf("Clear() output = %q, want Kitty delete sequence", out.String())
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

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	defer inR.Close()
	defer inW.Close()
	defer outR.Close()
	defer outW.Close()

	var probedSHMPath string
	doneResponder := make(chan error, 1)
	go func() {
		defer close(doneResponder)
		chunk, err := readSingleKittyAPC(outR)
		if err != nil {
			doneResponder <- err
			return
		}
		if chunk.params["a"] != "q" || chunk.params["t"] != "s" {
			doneResponder <- io.ErrUnexpectedEOF
			return
		}
		nameBytes, err := base64.StdEncoding.DecodeString(chunk.payload)
		if err != nil {
			doneResponder <- err
			return
		}
		probedSHMPath = filepath.Join("/dev/shm", strings.TrimPrefix(string(nameBytes), "/"))
		if data, err := os.ReadFile(probedSHMPath); err != nil || len(data) != 4 {
			doneResponder <- os.ErrNotExist
			return
		}
		// Interleave early user input and split the Kitty response across writes.
		_, _ = inW.Write([]byte("hi\x1b[A\x1b_Gi=" + chunk.params["i"] + ";"))
		time.Sleep(5 * time.Millisecond)
		_, _ = inW.Write([]byte("OK\x1b\\!"))
	}()

	r := term.NewRenderer(outW)
	r.SetProbeTimeout(200 * time.Millisecond)
	t.Cleanup(func() { _ = r.Close() })

	res, err := r.Probe(t.Context(), inR)
	if err != nil {
		t.Fatalf("Probe() error = %v", err)
	}
	if respErr := <-doneResponder; respErr != nil {
		t.Fatalf("virtual terminal responder error = %v", respErr)
	}
	if res.Mode != term.GraphicsModeSHM || r.Mode() != term.GraphicsModeSHM {
		t.Fatalf("Probe mode = %q (renderer %q), want %q", res.Mode, r.Mode(), term.GraphicsModeSHM)
	}
	if string(res.Prefetched) != "hi\x1b[A!" {
		t.Fatalf("Prefetched = %q, want %q", string(res.Prefetched), "hi\x1b[A!")
	}
	if _, err := os.Stat(probedSHMPath); !os.IsNotExist(err) {
		t.Fatalf("probe shm %s not cleaned up after Probe(), err = %v", probedSHMPath, err)
	}
}

func TestRendererProbeFallsBackFromSHMToFile(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	defer inR.Close()
	defer inW.Close()
	defer outR.Close()
	defer outW.Close()

	var probedFilePath string
	doneResponder := make(chan error, 1)
	go func() {
		defer close(doneResponder)
		for range 2 {
			chunk, err := readSingleKittyAPC(outR)
			if err != nil {
				doneResponder <- err
				return
			}
			switch chunk.params["t"] {
			case "s":
				_, _ = inW.Write([]byte("\x1b_Gi=" + chunk.params["i"] + ";ENOSYS\x1b\\"))
			case "f":
				pathBytes, err := base64.StdEncoding.DecodeString(chunk.payload)
				if err != nil {
					doneResponder <- err
					return
				}
				probedFilePath = string(pathBytes)
				if data, err := os.ReadFile(probedFilePath); err != nil || len(data) != 4 {
					doneResponder <- os.ErrNotExist
					return
				}
				_, _ = inW.Write([]byte("\x1b_Gi=" + chunk.params["i"] + ";OK\x1b\\"))
				return
			}
		}
	}()

	r := term.NewRenderer(outW)
	r.SetProbeTimeout(200 * time.Millisecond)
	t.Cleanup(func() { _ = r.Close() })

	res, err := r.Probe(t.Context(), inR)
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

func TestRendererProbeFallsBackToInlineAndKeepsEarlyInputOnTimeout(t *testing.T) {
	t.Run("explicit errors", func(t *testing.T) {
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		defer inR.Close()
		defer inW.Close()
		defer outR.Close()
		defer outW.Close()

		go func() {
			for range 2 {
				chunk, err := readSingleKittyAPC(outR)
				if err != nil {
					return
				}
				_, _ = inW.Write([]byte("\x1b_Gi=" + chunk.params["i"] + ";ENOSYS\x1b\\"))
			}
		}()

		r := term.NewRenderer(outW)
		r.SetProbeTimeout(200 * time.Millisecond)
		t.Cleanup(func() { _ = r.Close() })

		res, err := r.Probe(t.Context(), inR)
		if err != nil {
			t.Fatalf("Probe() error = %v", err)
		}
		if res.Mode != term.GraphicsModeInline {
			t.Fatalf("Probe mode = %q, want %q", res.Mode, term.GraphicsModeInline)
		}
	})

	t.Run("timeout preserves typed keys", func(t *testing.T) {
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
		if err != nil {
			t.Fatalf("Probe() error = %v", err)
		}
		if res.Mode != term.GraphicsModeInline {
			t.Fatalf("Probe mode = %q, want %q", res.Mode, term.GraphicsModeInline)
		}
		if string(res.Prefetched) != "q\x1b" {
			t.Fatalf("Prefetched = %q, want %q", string(res.Prefetched), "q\x1b")
		}
	})

	t.Run("nil reader", func(t *testing.T) {
		var out bytes.Buffer
		r := term.NewRenderer(&out)
		res, err := r.Probe(t.Context(), nil)
		if err != nil {
			t.Fatalf("Probe(nil) error = %v", err)
		}
		if res.Mode != term.GraphicsModeInline {
			t.Fatalf("Probe(nil) mode = %q, want %q", res.Mode, term.GraphicsModeInline)
		}
	})

	t.Run("pipe timeout continuation preserves subsequent writes", func(t *testing.T) {
		inR, inW := io.Pipe()
		defer inR.Close()
		defer inW.Close()

		var out bytes.Buffer
		r := term.NewRenderer(&out)
		r.SetProbeTimeout(25 * time.Millisecond)
		t.Cleanup(func() { _ = r.Close() })

		res, err := r.Probe(t.Context(), inR)
		if err != nil {
			t.Fatalf("Probe() error = %v", err)
		}
		if res.Mode != term.GraphicsModeInline {
			t.Fatalf("Probe mode = %q, want %q", res.Mode, term.GraphicsModeInline)
		}
		if res.Input == nil {
			t.Fatal("Probe().Input = nil, want continuation reader")
		}

		go func() {
			_, _ = io.WriteString(inW, "hello-world")
			_ = inW.Close()
		}()

		got, err := io.ReadAll(res.Input)
		if err != nil {
			t.Fatalf("io.ReadAll(res.Input) error = %v", err)
		}
		if string(got) != "hello-world" {
			t.Fatalf("continuation read = %q, want %q", string(got), "hello-world")
		}
	})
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

		raw := out.String()
		if !strings.HasPrefix(raw, "\x1b[?2026h") || !strings.HasSuffix(raw, "\x1b[?2026l") {
			t.Fatalf("frame %d missing sync output wrapper: %q", i, raw)
		}

		chunks := extractKittyAPCs(t, raw)
		if i == 0 && len(chunks) != 1 {
			t.Fatalf("frame 0 chunk count = %d, want 1", len(chunks))
		}
		if i > 0 && len(chunks) != 2 {
			t.Fatalf("frame %d chunk count = %d, want 2 (transmit + delete prev)", i, len(chunks))
		}

		tx := chunks[0]
		if tx.params["a"] != "T" || tx.params["t"] != "s" || tx.params["f"] != "32" || tx.params["p"] != "1" || tx.params["C"] != "1" || tx.params["q"] != "2" {
			t.Fatalf("frame %d unexpected params: %v", i, tx.params)
		}
		if tx.params["s"] != strconv.Itoa(d[0]) || tx.params["v"] != strconv.Itoa(d[1]) {
			t.Fatalf("frame %d dims = %sx%s, want %dx%d", i, tx.params["s"], tx.params["v"], d[0], d[1])
		}

		nameBytes, err := base64.StdEncoding.DecodeString(tx.payload)
		if err != nil {
			t.Fatalf("frame %d decode shm name: %v", i, err)
		}
		shmName := string(nameBytes)
		seenSHMNames = append(seenSHMNames, shmName)

		shmPath := filepath.Join("/dev/shm", strings.TrimPrefix(shmName, "/"))
		gotRGBA, err := os.ReadFile(shmPath)
		if err != nil {
			t.Fatalf("frame %d ReadFile(%s) error = %v", i, shmPath, err)
		}
		if !bytes.Equal(gotRGBA, rgba) {
			t.Fatalf("frame %d shm RGBA mismatch", i)
		}
		// Simulate terminal unlinking consumed SHM objects on early frames.
		if i < 4 {
			_ = os.Remove(shmPath)
		}

		if i > 0 {
			del := chunks[1]
			if del.params["a"] != "d" || del.params["d"] != "I" || del.params["i"] != prevID {
				t.Fatalf("frame %d delete params = %v, want a=d,d=I,i=%s", i, del.params, prevID)
			}
			if tx.params["i"] == prevID {
				t.Fatalf("frame %d reused active image id %s instead of alternating", i, prevID)
			}
		}
		prevID = tx.params["i"]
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
		raw := out.String()
		if !strings.HasPrefix(raw, "\x1b[?2026h") || !strings.HasSuffix(raw, "\x1b[?2026l") {
			t.Fatalf("frame %d missing sync output wrapper", i)
		}
		chunks := extractKittyAPCs(t, raw)
		tx := chunks[0]
		if tx.params["a"] != "T" || tx.params["t"] != "f" || tx.params["f"] != "32" {
			t.Fatalf("frame %d unexpected params: %v", i, tx.params)
		}
		pathBytes, err := base64.StdEncoding.DecodeString(tx.payload)
		if err != nil {
			t.Fatalf("frame %d decode temp path: %v", i, err)
		}
		filePath := string(pathBytes)
		paths = append(paths, filePath)

		got, err := os.ReadFile(filePath)
		if err != nil {
			t.Fatalf("frame %d ReadFile(%s) error = %v", i, filePath, err)
		}
		if !bytes.Equal(got, rgba) {
			t.Fatalf("frame %d temp file RGBA mismatch", i)
		}
	}

	// Oldest temp file should have been evicted once ring rotated past capacity.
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
	tempDir := filepath.Dir(paths[len(paths)-1])
	if _, err := os.Stat(tempDir); !os.IsNotExist(err) {
		t.Fatalf("temp dir %s leaked after Close(), err = %v", tempDir, err)
	}
}

func TestRendererInlineModeAlternatesImageIDsAndCleansPreviousOnResize(t *testing.T) {
	var out bytes.Buffer
	r := term.NewRenderer(&out)
	t.Cleanup(func() { _ = r.Close() })

	if err := r.RenderRGBA(4, 3, makePatternRGBA(4, 3, 1)); err != nil {
		t.Fatalf("frame 1 RenderRGBA() error = %v", err)
	}
	frame1Chunks := extractKittyAPCs(t, out.String())
	if len(frame1Chunks) != 1 || frame1Chunks[0].params["i"] != "1" {
		t.Fatalf("frame 1 chunks = %+v, want single i=1 chunk", frame1Chunks)
	}

	out.Reset()
	if err := r.RenderRGBA(2, 2, makePatternRGBA(2, 2, 2)); err != nil {
		t.Fatalf("frame 2 RenderRGBA() error = %v", err)
	}
	frame2Raw := out.String()
	if !strings.HasPrefix(frame2Raw, "\x1b[?2026h") || !strings.HasSuffix(frame2Raw, "\x1b[?2026l") {
		t.Fatalf("frame 2 missing sync output wrapper")
	}
	frame2Chunks := extractKittyAPCs(t, frame2Raw)
	if len(frame2Chunks) != 2 {
		t.Fatalf("frame 2 chunks = %d, want 2", len(frame2Chunks))
	}
	if frame2Chunks[0].params["i"] != "2" {
		t.Fatalf("frame 2 tx id = %q, want 2", frame2Chunks[0].params["i"])
	}
	if frame2Chunks[1].params["a"] != "d" || frame2Chunks[1].params["d"] != "I" || frame2Chunks[1].params["i"] != "1" {
		t.Fatalf("frame 2 delete = %v, want a=d,d=I,i=1", frame2Chunks[1].params)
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
