package media_test

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/media"
)

func TestRawEncoderDecoderRoundTripAndResize(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	t.Setenv("PLAYWRIGHT_BROWSERS_PATH", t.TempDir())

	enc, err := media.NewEncoder(media.EncoderConfig{Codec: media.CodecRaw})
	if err != nil {
		t.Fatalf("NewEncoder(raw) error = %v", err)
	}
	defer enc.Close()

	provider, ok := enc.(media.ActiveEncoderProvider)
	if !ok {
		t.Fatal("RawEncoder does not implement media.ActiveEncoderProvider")
	}
	if got := provider.ActiveEncoder(); got != string(media.CodecRaw) {
		t.Fatalf("RawEncoder.ActiveEncoder() = %q, want %q", got, media.CodecRaw)
	}

	dec, err := media.NewDecoder(media.DecoderConfig{Codec: media.CodecRaw})
	if err != nil {
		t.Fatalf("NewDecoder(raw) error = %v", err)
	}
	defer dec.Close()

	// Odd dimensions and padded stride must be preserved losslessly without ffmpeg.
	stride := 5*4 + 8
	src := make([]byte, stride*3)
	for y := range 3 {
		for x := range 5 {
			off := y*stride + x*4
			src[off] = byte(10 + x*40)
			src[off+1] = byte(20 + y*60)
			src[off+2] = byte(x + y)
			src[off+3] = 255
		}
	}

	in := &media.Frame{
		Width:     5,
		Height:    3,
		Stride:    stride,
		Format:    media.PixelFormatRGBA,
		Data:      src,
		Timestamp: 42 * time.Millisecond,
	}
	pkt, err := enc.Encode(in)
	if err != nil {
		t.Fatalf("Encode() error = %v", err)
	}
	if pkt.Codec != media.CodecRaw || !pkt.KeyFrame || pkt.Timestamp != in.Timestamp {
		t.Fatalf("EncodedPacket metadata = %+v, want codec=raw keyframe=true ts=%v", pkt, in.Timestamp)
	}

	got, err := dec.Decode(pkt)
	if err != nil {
		t.Fatalf("Decode() error = %v", err)
	}
	if got.Width != 5 || got.Height != 3 || got.Stride != 20 || got.Format != media.PixelFormatRGBA || got.Timestamp != in.Timestamp {
		t.Fatalf("decoded frame metadata = %+v, want 5x3 stride=20 rgba ts=%v", got, in.Timestamp)
	}
	for y := range 3 {
		srcRow := src[y*stride : y*stride+20]
		gotRow := got.Data[y*20 : (y+1)*20]
		if !bytes.Equal(gotRow, srcRow) {
			t.Fatalf("row %d mismatch: got %x, want %x", y, gotRow, srcRow)
		}
	}

	// Dynamic resize to a different dimension works immediately with no reconfigure delay.
	nextRGBA := bytes.Repeat([]byte{224, 32, 32, 255}, 7*4)
	pkt2, err := enc.Encode(&media.Frame{
		Width:     7,
		Height:    4,
		Format:    media.PixelFormatRGBA,
		Data:      nextRGBA,
		Timestamp: 84 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Encode(resized) error = %v", err)
	}
	got2, err := dec.Decode(pkt2)
	if err != nil {
		t.Fatalf("Decode(resized) error = %v", err)
	}
	if got2.Width != 7 || got2.Height != 4 || !bytes.Equal(got2.Data, nextRGBA) {
		t.Fatalf("resized frame = %dx%d match=%v, want 7x4 exact RGBA", got2.Width, got2.Height, bytes.Equal(got2.Data, nextRGBA))
	}
}

func TestRawEncoderDecoderRejectInvalidInputs(t *testing.T) {
	enc := media.NewRawEncoder()
	if _, err := enc.Encode(nil); err == nil {
		t.Fatal("Encode(nil) error = nil, want error")
	}
	if _, err := enc.Encode(&media.Frame{Width: 2, Height: 2, Format: "yuv420p", Data: make([]byte, 16)}); err == nil {
		t.Fatal("Encode(non-rgba) error = nil, want error")
	}
	if _, err := enc.Encode(&media.Frame{Width: 0, Height: 2, Format: media.PixelFormatRGBA}); err == nil {
		t.Fatal("Encode(zero width) error = nil, want error")
	}
	if _, err := enc.Encode(&media.Frame{Width: 2, Height: 2, Format: media.PixelFormatRGBA, Data: make([]byte, 8)}); err == nil {
		t.Fatal("Encode(short data) error = nil, want error")
	}
	_ = enc.Close()
	if _, err := enc.Encode(&media.Frame{Width: 1, Height: 1, Format: media.PixelFormatRGBA, Data: make([]byte, 4)}); err == nil {
		t.Fatal("Encode(after close) error = nil, want error")
	}

	dec := media.NewRawDecoder()
	if _, err := dec.Decode(nil); err == nil {
		t.Fatal("Decode(nil) error = nil, want error")
	}
	if _, err := dec.Decode(&media.EncodedPacket{Codec: media.CodecH264, Data: []byte("TCBR")}); err == nil {
		t.Fatal("Decode(h264) error = nil, want error")
	}
	if _, err := dec.Decode(&media.EncodedPacket{Codec: media.CodecRaw, Data: []byte("BAD!00000000")}); err == nil {
		t.Fatal("Decode(bad magic) error = nil, want error")
	}

	truncated := make([]byte, 12+4)
	copy(truncated[0:4], "TCBR")
	binary.BigEndian.PutUint32(truncated[4:8], 2)
	binary.BigEndian.PutUint32(truncated[8:12], 2)
	if _, err := dec.Decode(&media.EncodedPacket{Codec: media.CodecRaw, Data: truncated}); err == nil {
		t.Fatal("Decode(truncated payload) error = nil, want error")
	}
	_ = dec.Close()
	if _, err := dec.Decode(&media.EncodedPacket{Codec: media.CodecRaw, Data: truncated}); err == nil {
		t.Fatal("Decode(after close) error = nil, want error")
	}
}
