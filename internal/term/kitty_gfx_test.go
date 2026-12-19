package term_test

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"io"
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
