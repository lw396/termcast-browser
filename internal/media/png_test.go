package media_test

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/png"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/media"
)

func encodeTestPNG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode() error = %v", err)
	}
	return buf.Bytes()
}

func makeTwoTonePNGImage(size image.Point, left, right color.RGBA) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, size.X, size.Y))
	for y := range size.Y {
		for x := range size.X {
			if x < size.X/2 {
				img.SetRGBA(x, y, left)
			} else {
				img.SetRGBA(x, y, right)
			}
		}
	}
	return img
}

func TestPNGDecoderExactPixelRoundTripAndErrors(t *testing.T) {
	dec := media.NewPNGDecoder()
	t.Cleanup(func() { _ = dec.Close() })

	left := color.RGBA{R: 230, G: 25, B: 75, A: 255}
	right := color.RGBA{R: 60, G: 180, B: 75, A: 255}
	pngBytes := encodeTestPNG(t, makeTwoTonePNGImage(image.Pt(8, 6), left, right))

	frame, err := dec.Decode(&media.EncodedPacket{
		Codec:     media.CodecPNG,
		Data:      pngBytes,
		Timestamp: 42 * time.Millisecond,
		KeyFrame:  true,
	})
	if err != nil {
		t.Fatalf("PNGDecoder.Decode() error = %v", err)
	}
	if frame.Width != 8 || frame.Height != 6 || frame.Stride != 32 || frame.Format != media.PixelFormatRGBA {
		t.Fatalf("decoded frame metadata = %dx%d stride=%d format=%q", frame.Width, frame.Height, frame.Stride, frame.Format)
	}
	if frame.Timestamp != 42*time.Millisecond {
		t.Fatalf("decoded timestamp = %v, want 42ms", frame.Timestamp)
	}

	leftOff := (3*8 + 1) * 4
	rightOff := (3*8 + 6) * 4
	gotLeft := color.RGBA{R: frame.Data[leftOff], G: frame.Data[leftOff+1], B: frame.Data[leftOff+2], A: frame.Data[leftOff+3]}
	gotRight := color.RGBA{R: frame.Data[rightOff], G: frame.Data[rightOff+1], B: frame.Data[rightOff+2], A: frame.Data[rightOff+3]}
	if gotLeft != left || gotRight != right {
		t.Fatalf("decoded pixels = left %v right %v, want left %v right %v", gotLeft, gotRight, left, right)
	}

	if _, err := dec.Decode(&media.EncodedPacket{Codec: media.CodecH264, Data: pngBytes}); err == nil {
		t.Fatal("PNGDecoder.Decode(h264) error = nil, want error")
	}
	if _, err := dec.Decode(&media.EncodedPacket{Codec: media.CodecPNG, Data: []byte("not-a-png")}); err == nil {
		t.Fatal("PNGDecoder.Decode(corrupt) error = nil, want error")
	}
	if err := dec.Close(); err != nil {
		t.Fatalf("PNGDecoder.Close() error = %v", err)
	}
	if _, err := dec.Decode(&media.EncodedPacket{Codec: media.CodecPNG, Data: pngBytes}); err == nil {
		t.Fatal("PNGDecoder.Decode(closed) error = nil, want error")
	}
}

type stubPrimaryDecoder struct {
	calls  int
	closed bool
}

func (s *stubPrimaryDecoder) Decode(pkt *media.EncodedPacket) (*media.Frame, error) {
	s.calls++
	return &media.Frame{
		Width:     2,
		Height:    2,
		Stride:    8,
		Format:    media.PixelFormatRGBA,
		Data:      bytes.Repeat([]byte{0x10, 0x20, 0x30, 0xff}, 4),
		Timestamp: pkt.Timestamp,
	}, nil
}

func (s *stubPrimaryDecoder) Close() error {
	s.closed = true
	return nil
}

func TestMixedDecoderRoutesByPacketCodec(t *testing.T) {
	primary := &stubPrimaryDecoder{}
	mixed := media.NewMixedDecoder(primary)

	// Primary video packet routes to primary decoder.
	f1, err := mixed.Decode(&media.EncodedPacket{
		Codec:     media.CodecH264,
		Data:      []byte{0x01, 0x02},
		Timestamp: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("MixedDecoder.Decode(h264) error = %v", err)
	}
	if f1.Width != 2 || primary.calls != 1 {
		t.Fatalf("primary decode got width=%d calls=%d, want 2 and 1", f1.Width, primary.calls)
	}

	// PNG packet bypasses primary decoder and decodes exact lossless RGBA.
	exact := color.RGBA{R: 12, G: 234, B: 156, A: 255}
	pngBytes := encodeTestPNG(t, makeTwoTonePNGImage(image.Pt(4, 4), exact, exact))
	f2, err := mixed.Decode(&media.EncodedPacket{
		Codec:     media.CodecPNG,
		Data:      pngBytes,
		Timestamp: 20 * time.Millisecond,
		KeyFrame:  true,
	})
	if err != nil {
		t.Fatalf("MixedDecoder.Decode(png) error = %v", err)
	}
	if primary.calls != 1 {
		t.Fatalf("PNG packet unexpectedly called primary decoder (calls=%d)", primary.calls)
	}
	got := color.RGBA{R: f2.Data[0], G: f2.Data[1], B: f2.Data[2], A: f2.Data[3]}
	if f2.Width != 4 || f2.Height != 4 || got != exact {
		t.Fatalf("PNG decoded = %dx%d color=%v, want 4x4 %v", f2.Width, f2.Height, got, exact)
	}

	// Subsequent primary packet still routes cleanly to primary decoder.
	if _, err := mixed.Decode(&media.EncodedPacket{
		Codec:     media.CodecH264,
		Data:      []byte{0x03, 0x04},
		Timestamp: 30 * time.Millisecond,
	}); err != nil {
		t.Fatalf("MixedDecoder.Decode(second h264) error = %v", err)
	}
	if primary.calls != 2 {
		t.Fatalf("primary calls = %d, want 2", primary.calls)
	}

	if err := mixed.Close(); err != nil {
		t.Fatalf("MixedDecoder.Close() error = %v", err)
	}
	if !primary.closed {
		t.Fatal("MixedDecoder.Close() did not close primary decoder")
	}
	if _, err := mixed.Decode(&media.EncodedPacket{Codec: media.CodecPNG, Data: pngBytes}); err == nil {
		t.Fatal("MixedDecoder.Decode(closed) error = nil, want error")
	}
}

func TestMixedDecoderTileDiffAnchorCompositeAndVideoInvalidation(t *testing.T) {
	primary := &stubPrimaryDecoder{}
	mixed := media.NewMixedDecoderWithTileDiff(primary)
	t.Cleanup(func() { _ = mixed.Close() })

	bg := color.RGBA{R: 15, G: 30, B: 45, A: 255}
	spot := color.RGBA{R: 245, G: 130, B: 49, A: 255}
	pngBytes := encodeTestPNG(t, makeTwoTonePNGImage(image.Pt(128, 128), bg, bg))

	tileEnc := media.NewTileDiffEncoder(media.TileDiffConfig{TileSize: 64, MotionThreshold: 0.5})
	if err := tileEnc.SetAnchorPNG(pngBytes); err != nil {
		t.Fatalf("tileEnc.SetAnchorPNG() error = %v", err)
	}
	updated := makeSolidRGBAFrame(image.Pt(128, 128), bg, 25*time.Millisecond)
	fillFrameRect(updated, image.Rect(10, 10, 30, 30), spot)
	res, err := tileEnc.Encode(updated)
	if err != nil || res.Outcome != media.TileDiffEncoded {
		t.Fatalf("tileEnc.Encode() = (%+v, %v)", res, err)
	}

	// Tile packet before any PNG anchor returns ErrAwaitingKeyFrame.
	if _, err := mixed.Decode(res.Packet); !errors.Is(err, media.ErrAwaitingKeyFrame) {
		t.Fatalf("Decode(tile before PNG) error = %v, want ErrAwaitingKeyFrame", err)
	}

	// PNG packet establishes lossless anchor.
	if _, err := mixed.Decode(&media.EncodedPacket{
		Codec:     media.CodecPNG,
		Data:      pngBytes,
		Timestamp: 10 * time.Millisecond,
		KeyFrame:  true,
	}); err != nil {
		t.Fatalf("Decode(png) error = %v", err)
	}

	// Tile packet composites cleanly onto PNG anchor without invoking primary decoder.
	gotTile, err := mixed.Decode(res.Packet)
	if err != nil {
		t.Fatalf("Decode(tile after PNG) error = %v", err)
	}
	if primary.calls != 0 {
		t.Fatalf("tile packet invoked primary decoder (%d calls)", primary.calls)
	}
	if !bytes.Equal(gotTile.Data, updated.Data) {
		t.Fatal("composited tile frame did not match exact expected RGBA")
	}

	// Primary video frame invalidates tile anchor so stale tile packet returns ErrAwaitingKeyFrame.
	if _, err := mixed.Decode(&media.EncodedPacket{
		Codec:     media.CodecH264,
		Data:      []byte{0x01, 0x02},
		Timestamp: 35 * time.Millisecond,
		KeyFrame:  true,
	}); err != nil {
		t.Fatalf("Decode(h264) error = %v", err)
	}
	if primary.calls != 1 {
		t.Fatalf("primary calls = %d, want 1", primary.calls)
	}
	if _, err := mixed.Decode(res.Packet); !errors.Is(err, media.ErrAwaitingKeyFrame) {
		t.Fatalf("Decode(stale tile after video) error = %v, want ErrAwaitingKeyFrame", err)
	}

	// Plain MixedDecoder without tile diff rejects CodecTile cleanly.
	plain := media.NewMixedDecoder(&stubPrimaryDecoder{})
	t.Cleanup(func() { _ = plain.Close() })
	if _, err := plain.Decode(res.Packet); err == nil {
		t.Fatal("plain MixedDecoder.Decode(tile) error = nil, want error")
	}
}
