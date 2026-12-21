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
	if params["a"] != "T" || params["f"] != "24" || params["t"] != "d" || params["o"] != "z" || params["q"] != "2" {
		t.Fatalf("unexpected Kitty control params: %v", params)
	}
	if params["s"] != strconv.Itoa(width) || params["v"] != strconv.Itoa(height) {
		t.Fatalf("Kitty dimensions = %sx%s, want %dx%d", params["s"], params["v"], width, height)
	}
	wantRGB := stripAlpha(rgba)
	if !bytes.Equal(decoded, wantRGB) {
		t.Fatalf("decoded RGB mismatch: got %d bytes, want %d bytes", len(decoded), len(wantRGB))
	}
}

func TestRendererInlineReusesCompressionBuffersAcrossResizes(t *testing.T) {
	var out bytes.Buffer
	r := term.NewRenderer(&out)
	t.Cleanup(func() { _ = r.Close() })

	dims := [][2]int{{4, 3}, {12, 8}, {3, 2}}
	for i, d := range dims {
		out.Reset()
		rgba := makePatternRGBA(d[0], d[1], byte(30+i*17))
		if err := r.RenderRGBA(d[0], d[1], rgba); err != nil {
			t.Fatalf("frame %d RenderRGBA() error = %v", i, err)
		}
		params, decoded := parseKittyGraphicsFrame(t, out.String())
		if params["f"] != "24" || params["s"] != strconv.Itoa(d[0]) || params["v"] != strconv.Itoa(d[1]) {
			t.Fatalf("frame %d unexpected params: %v", i, params)
		}
		if !bytes.Equal(decoded, stripAlpha(rgba)) {
			t.Fatalf("frame %d decoded RGB mismatch", i)
		}
	}
}

func stripAlpha(rgba []byte) []byte {
	rgb := make([]byte, (len(rgba)/4)*3)
	for i, j := 0, 0; i < len(rgba); i, j = i+4, j+3 {
		rgb[j] = rgba[i]
		rgb[j+1] = rgba[i+1]
		rgb[j+2] = rgba[i+2]
	}
	return rgb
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
	if !bytes.Equal(decoded, stripAlpha(rgba)) {
		t.Fatal("reconstructed multi-chunk RGB pixels do not match input")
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

func TestRendererSetCanvasCellsEmitsPlacementColumnsAndRows(t *testing.T) {
	for _, mode := range []term.GraphicsMode{term.GraphicsModeInline, term.GraphicsModeFile, term.GraphicsModeSHM} {
		t.Run(string(mode), func(t *testing.T) {
			if mode == term.GraphicsModeSHM {
				if _, err := os.Stat("/dev/shm"); err != nil {
					t.Skip("/dev/shm unavailable")
				}
			}
			var out bytes.Buffer
			r := term.NewRenderer(&out)
			r.SetMode(mode)
			r.SetCanvasCells(80, 22)
			t.Cleanup(func() { _ = r.Close() })

			if err := r.RenderRGBA(4, 3, makePatternRGBA(4, 3, 7)); err != nil {
				t.Fatalf("RenderRGBA() error = %v", err)
			}
			chunks := extractKittyAPCs(t, out.String())
			if len(chunks) == 0 {
				t.Fatal("expected Kitty APC chunks")
			}
			if chunks[0].params["c"] != "80" || chunks[0].params["r"] != "22" {
				t.Fatalf("placement params = c:%q r:%q, want c:80 r:22 (all=%v)", chunks[0].params["c"], chunks[0].params["r"], chunks[0].params)
			}

			out.Reset()
			r.SetCanvasCells(0, 0)
			if err := r.RenderRGBA(4, 3, makePatternRGBA(4, 3, 8)); err != nil {
				t.Fatalf("RenderRGBA(cleared cells) error = %v", err)
			}
			cleared := extractKittyAPCs(t, out.String())
			if _, hasC := cleared[0].params["c"]; hasC {
				t.Fatalf("unexpected c param when cleared: %v", cleared[0].params)
			}
			if _, hasR := cleared[0].params["r"]; hasR {
				t.Fatalf("unexpected r param when cleared: %v", cleared[0].params)
			}
		})
	}
}

func TestRendererClearDeletesActivePlacementWithoutClosingResources(t *testing.T) {
	t.Run("FileModePreservesTempDirAndResumes", func(t *testing.T) {
		var out bytes.Buffer
		r := term.NewRenderer(&out)
		r.SetMode(term.GraphicsModeFile)
		t.Cleanup(func() { _ = r.Close() })

		rgba1 := makePatternRGBA(4, 3, 21)
		if err := r.RenderRGBA(4, 3, rgba1); err != nil {
			t.Fatalf("first RenderRGBA() error = %v", err)
		}
		firstPath := verifyRenderedTempFileFrame(t, out.String(), rgba1)
		tempDir := filepath.Dir(firstPath)

		out.Reset()
		if err := r.Clear(); err != nil {
			t.Fatalf("Clear() error = %v", err)
		}
		raw := out.String()
		if !strings.HasPrefix(raw, "\x1b[?2026h") || !strings.HasSuffix(raw, "\x1b[?2026l") {
			t.Fatalf("Clear() missing sync wrapper: %q", raw)
		}
		chunks := extractKittyAPCs(t, raw)
		if len(chunks) != 1 || chunks[0].params["a"] != "d" {
			t.Fatalf("Clear() chunks = %+v, want single Kitty delete sequence", chunks)
		}
		if _, err := os.Stat(tempDir); err != nil {
			t.Fatalf("tempDir %s torn down by Clear(): %v", tempDir, err)
		}

		out.Reset()
		rgba2 := makePatternRGBA(4, 3, 42)
		if err := r.RenderRGBA(4, 3, rgba2); err != nil {
			t.Fatalf("RenderRGBA() after Clear() error = %v", err)
		}
		secondPath := verifyRenderedTempFileFrame(t, out.String(), rgba2)
		if filepath.Dir(secondPath) != tempDir {
			t.Fatalf("second frame tempDir = %s, want reused %s", filepath.Dir(secondPath), tempDir)
		}
		if chunks := extractKittyAPCs(t, out.String()); len(chunks) != 1 {
			t.Fatalf("post-Clear frame chunks = %d, want 1 (no redundant delete of already-cleared id)", len(chunks))
		}
	})

	t.Run("ClearWithoutActiveImageAndAfterClose", func(t *testing.T) {
		var out bytes.Buffer
		r := term.NewRenderer(&out)
		if err := r.Clear(); err != nil {
			t.Fatalf("Clear() with no active image error = %v", err)
		}
		if !strings.Contains(out.String(), "\x1b_Ga=d,") {
			t.Fatalf("Clear() output = %q, want Kitty delete sequence", out.String())
		}
		if err := r.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
		out.Reset()
		if err := r.Clear(); err != nil {
			t.Fatalf("Clear() after Close() error = %v", err)
		}
		if out.Len() != 0 {
			t.Fatalf("Clear() after Close() wrote %q, want no-op", out.String())
		}
	})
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
