package media_test

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/media"
)

func makeSolidRGBAFrame(size image.Point, c color.RGBA, ts time.Duration) *media.Frame {
	data := make([]byte, size.X*size.Y*4)
	for i := 0; i < len(data); i += 4 {
		data[i] = c.R
		data[i+1] = c.G
		data[i+2] = c.B
		data[i+3] = c.A
	}
	return &media.Frame{
		Width:     size.X,
		Height:    size.Y,
		Stride:    size.X * 4,
		Format:    media.PixelFormatRGBA,
		Data:      data,
		Timestamp: ts,
	}
}

func fillFrameRect(frame *media.Frame, rect image.Rectangle, c color.RGBA) {
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		for x := rect.Min.X; x < rect.Max.X; x++ {
			off := y*frame.Stride + x*4
			frame.Data[off] = c.R
			frame.Data[off+1] = c.G
			frame.Data[off+2] = c.B
			frame.Data[off+3] = c.A
		}
	}
}

func framePixelAt(frame *media.Frame, x, y int) color.RGBA {
	off := y*frame.Stride + x*4
	return color.RGBA{
		R: frame.Data[off],
		G: frame.Data[off+1],
		B: frame.Data[off+2],
		A: frame.Data[off+3],
	}
}

func TestTileDiffRoundTripWithNonAlignedDimensions(t *testing.T) {
	bg := color.RGBA{R: 20, G: 40, B: 60, A: 255}
	accent := color.RGBA{R: 230, G: 25, B: 75, A: 255}
	corner := color.RGBA{R: 60, G: 180, B: 75, A: 255}

	// 150x100 partitions into 3x2 = 6 tiles of 64x64 with partial edge tiles (22x64, 64x36, 22x36).
	size := image.Pt(150, 100)
	anchor := makeSolidRGBAFrame(size, bg, 10*time.Millisecond)
	enc := media.NewTileDiffEncoder(media.TileDiffConfig{TileSize: 64, MotionThreshold: 0.4})
	dec := media.NewTileDiffDecoder()
	t.Cleanup(func() { _ = dec.Close() })

	if err := enc.SetAnchor(anchor); err != nil {
		t.Fatalf("enc.SetAnchor() error = %v", err)
	}
	if err := dec.SetAnchor(anchor); err != nil {
		t.Fatalf("dec.SetAnchor() error = %v", err)
	}

	// Mutate a localized box in the bottom-right partial edge tile (tx=2, ty=1).
	next := makeSolidRGBAFrame(size, bg, 20*time.Millisecond)
	fillFrameRect(next, image.Rect(130, 70, 148, 95), corner)

	res, err := enc.Encode(next)
	if err != nil {
		t.Fatalf("enc.Encode(next) error = %v", err)
	}
	if res.Outcome != media.TileDiffEncoded || res.DirtyTiles != 1 || res.TotalTiles != 6 {
		t.Fatalf("Encode() = {Outcome:%v Dirty:%d Total:%d}, want Encoded 1/6", res.Outcome, res.DirtyTiles, res.TotalTiles)
	}
	if res.Packet == nil || res.Packet.Codec != media.CodecTile || res.Packet.KeyFrame {
		t.Fatalf("unexpected packet metadata: %+v", res.Packet)
	}

	decoded, err := dec.Decode(res.Packet)
	if err != nil {
		t.Fatalf("dec.Decode() error = %v", err)
	}
	if decoded.Width != 150 || decoded.Height != 100 || decoded.Timestamp != 20*time.Millisecond {
		t.Fatalf("decoded metadata = %dx%d ts=%v", decoded.Width, decoded.Height, decoded.Timestamp)
	}
	if !bytes.Equal(decoded.Data, next.Data) {
		t.Fatal("decoded RGBA does not match exact lossless source frame")
	}

	// Second localized update in top-left tile preserves the earlier bottom-right update.
	next2 := makeSolidRGBAFrame(size, bg, 30*time.Millisecond)
	fillFrameRect(next2, image.Rect(130, 70, 148, 95), corner)
	fillFrameRect(next2, image.Rect(8, 12, 24, 28), accent)

	res2, err := enc.Encode(next2)
	if err != nil {
		t.Fatalf("enc.Encode(next2) error = %v", err)
	}
	if res2.Outcome != media.TileDiffEncoded || res2.DirtyTiles != 1 {
		t.Fatalf("Encode(next2) = {Outcome:%v Dirty:%d}, want Encoded 1 dirty tile", res2.Outcome, res2.DirtyTiles)
	}
	decoded2, err := dec.Decode(res2.Packet)
	if err != nil {
		t.Fatalf("dec.Decode(next2) error = %v", err)
	}
	if !bytes.Equal(decoded2.Data, next2.Data) {
		t.Fatal("second decoded RGBA does not match cumulative lossless source frame")
	}
	// Earlier returned decoded frame must not be aliased or mutated by subsequent Decode calls.
	if got := framePixelAt(decoded, 12, 16); got != bg {
		t.Fatalf("first decoded frame mutated by second Decode: got %v, want %v", got, bg)
	}
}

func TestTileDiffNoiseToleranceAndPNGAnchor(t *testing.T) {
	bg := color.RGBA{R: 100, G: 120, B: 140, A: 255}
	img := makeTwoTonePNGImage(image.Pt(128, 128), bg, bg)
	pngBytes := encodeTestPNG(t, img)

	enc := media.NewTileDiffEncoder(media.DefaultTileDiffConfig())
	if err := enc.SetAnchorPNG(pngBytes); err != nil {
		t.Fatalf("SetAnchorPNG() error = %v", err)
	}
	if !enc.HasAnchor() {
		t.Fatal("HasAnchor() = false after SetAnchorPNG")
	}

	// Minor JPEG-like channel jitter (<= DefaultTileChannelTolerance) across all tiles is ignored.
	noisy := makeSolidRGBAFrame(image.Pt(128, 128), color.RGBA{R: 104, G: 116, B: 145, A: 255}, 15*time.Millisecond)
	resNoisy, err := enc.Encode(noisy)
	if err != nil {
		t.Fatalf("Encode(noisy) error = %v", err)
	}
	if resNoisy.Outcome != media.TileDiffUnchanged || resNoisy.Packet != nil {
		t.Fatalf("Encode(noisy) = %+v, want TileDiffUnchanged", resNoisy)
	}

	// Localized change exceeding tolerance triggers tile encoding only for that tile.
	fillFrameRect(noisy, image.Rect(4, 4, 20, 20), color.RGBA{R: 255, G: 0, B: 0, A: 255})
	resChanged, err := enc.Encode(noisy)
	if err != nil {
		t.Fatalf("Encode(changed) error = %v", err)
	}
	if resChanged.Outcome != media.TileDiffEncoded || resChanged.DirtyTiles != 1 || resChanged.TotalTiles != 4 {
		t.Fatalf("Encode(changed) = {Outcome:%v Dirty:%d Total:%d}, want Encoded 1/4", resChanged.Outcome, resChanged.DirtyTiles, resChanged.TotalTiles)
	}
}

func TestTileDiffFallbackAndAnchorInvalidationOnMotionAndResize(t *testing.T) {
	bg := color.RGBA{R: 10, G: 20, B: 30, A: 255}
	fg := color.RGBA{R: 240, G: 220, B: 200, A: 255}
	enc := media.NewTileDiffEncoder(media.TileDiffConfig{TileSize: 64, MotionThreshold: 0.35})

	// Without anchor, Encode falls back to video.
	size := image.Pt(128, 128)
	f0 := makeSolidRGBAFrame(size, bg, time.Millisecond)
	res0, err := enc.Encode(f0)
	if err != nil || res0.Outcome != media.TileDiffFallbackVideo {
		t.Fatalf("Encode(unanchored) = (%+v, %v), want FallbackVideo", res0, err)
	}

	// Large-area motion (> 35%: 2 of 4 tiles = 50%) falls back to video and clears anchor.
	if err := enc.SetAnchor(f0); err != nil {
		t.Fatalf("SetAnchor() error = %v", err)
	}
	large := makeSolidRGBAFrame(size, bg, 2*time.Millisecond)
	fillFrameRect(large, image.Rect(0, 0, 128, 64), fg)
	resLarge, err := enc.Encode(large)
	if err != nil || resLarge.Outcome != media.TileDiffFallbackVideo || resLarge.DirtyTiles != 2 {
		t.Fatalf("Encode(large) = (%+v, %v), want FallbackVideo with 2 dirty tiles", resLarge, err)
	}
	if enc.HasAnchor() {
		t.Fatal("HasAnchor() = true after motion fallback, want false")
	}

	// Dimension change falls back to video and clears anchor.
	if err := enc.SetAnchor(f0); err != nil {
		t.Fatalf("SetAnchor() error = %v", err)
	}
	resized := makeSolidRGBAFrame(image.Pt(192, 128), bg, 3*time.Millisecond)
	resResize, err := enc.Encode(resized)
	if err != nil || resResize.Outcome != media.TileDiffFallbackVideo {
		t.Fatalf("Encode(resized) = (%+v, %v), want FallbackVideo", resResize, err)
	}
	if enc.HasAnchor() {
		t.Fatal("HasAnchor() = true after resize fallback, want false")
	}
}

func TestTileDiffDecoderAwaitingAnchorAndCorruptPacketIsolation(t *testing.T) {
	size := image.Pt(128, 128)
	bg := color.RGBA{R: 30, G: 60, B: 90, A: 255}
	fg := color.RGBA{R: 250, G: 100, B: 50, A: 255}
	anchor := makeSolidRGBAFrame(size, bg, time.Millisecond)
	changed := makeSolidRGBAFrame(size, bg, 2*time.Millisecond)
	fillFrameRect(changed, image.Rect(0, 0, 16, 16), fg)

	enc := media.NewTileDiffEncoder(media.TileDiffConfig{TileSize: 64, MotionThreshold: 0.5})
	_ = enc.SetAnchor(anchor)
	res, err := enc.Encode(changed)
	if err != nil || res.Outcome != media.TileDiffEncoded {
		t.Fatalf("Encode() = (%+v, %v)", res, err)
	}

	// Decoding without anchor returns ErrAwaitingKeyFrame.
	dec := media.NewTileDiffDecoder()
	t.Cleanup(func() { _ = dec.Close() })
	if _, err := dec.Decode(res.Packet); !errors.Is(err, media.ErrAwaitingKeyFrame) {
		t.Fatalf("Decode(unanchored) error = %v, want ErrAwaitingKeyFrame", err)
	}

	// Decoding with mismatched dimensions invalidates anchor and returns ErrAwaitingKeyFrame.
	if err := dec.SetAnchor(makeSolidRGBAFrame(image.Pt(64, 64), bg, time.Millisecond)); err != nil {
		t.Fatalf("SetAnchor(64x64) error = %v", err)
	}
	if _, err := dec.Decode(res.Packet); !errors.Is(err, media.ErrAwaitingKeyFrame) {
		t.Fatalf("Decode(mismatched dims) error = %v, want ErrAwaitingKeyFrame", err)
	}
	if dec.HasAnchor() {
		t.Fatal("HasAnchor() = true after dimension mismatch, want false")
	}

	// Corrupt packet returns error without corrupting valid anchor.
	if err := dec.SetAnchor(anchor); err != nil {
		t.Fatalf("SetAnchor(128x128) error = %v", err)
	}
	corrupt := bytes.Clone(res.Packet.Data)
	corrupt[len(corrupt)-1] ^= 0xff
	if _, err := dec.Decode(&media.EncodedPacket{Codec: media.CodecTile, Data: corrupt}); err == nil {
		t.Fatal("Decode(corrupt) error = nil, want error")
	}

	// Valid packet still decodes cleanly onto intact anchor.
	got, err := dec.Decode(res.Packet)
	if err != nil {
		t.Fatalf("Decode(valid after corrupt) error = %v", err)
	}
	if !bytes.Equal(got.Data, changed.Data) {
		t.Fatal("anchor was corrupted by failed decode")
	}
}

func TestTileDiffWithinThreshold(t *testing.T) {
	size := image.Pt(128, 128)
	bg := color.RGBA{R: 30, G: 60, B: 90, A: 255}
	fg := color.RGBA{R: 250, G: 100, B: 50, A: 255}
	prev := makeSolidRGBAFrame(size, bg, time.Millisecond)

	small := makeSolidRGBAFrame(size, bg, 2*time.Millisecond)
	fillFrameRect(small, image.Rect(0, 0, 16, 16), fg)
	dirty, ok := media.TileDiffWithinThreshold(prev, small, media.TileDiffConfig{TileSize: 64, MotionThreshold: 0.35})
	if !ok || dirty != 1 {
		t.Fatalf("TileDiffWithinThreshold(small) = (%d, %v), want (1, true)", dirty, ok)
	}

	large := makeSolidRGBAFrame(size, fg, 3*time.Millisecond)
	if _, ok := media.TileDiffWithinThreshold(prev, large, media.TileDiffConfig{TileSize: 64, MotionThreshold: 0.35}); ok {
		t.Fatal("TileDiffWithinThreshold(large) = true, want false")
	}

	mismatch := makeSolidRGBAFrame(image.Pt(64, 64), bg, 4*time.Millisecond)
	if _, ok := media.TileDiffWithinThreshold(prev, mismatch, media.TileDiffConfig{TileSize: 64, MotionThreshold: 0.35}); ok {
		t.Fatal("TileDiffWithinThreshold(mismatch) = true, want false")
	}
}

func TestTileDiffEncodeWithToleranceDetectsSubtleLosslessChangesAndIgnoresJPEGNoise(t *testing.T) {
	size := image.Pt(128, 128)
	bg := color.RGBA{R: 240, G: 242, B: 245, A: 255}
	subtleHover := color.RGBA{R: 236, G: 240, B: 245, A: 255}
	anchor := makeSolidRGBAFrame(size, bg, time.Millisecond)

	enc := media.NewTileDiffEncoder(media.DefaultTileDiffConfig())
	if err := enc.SetAnchor(anchor); err != nil {
		t.Fatalf("SetAnchor() error = %v", err)
	}
	dec := media.NewTileDiffDecoder()
	t.Cleanup(func() { _ = dec.Close() })
	if err := dec.SetAnchor(anchor); err != nil {
		t.Fatalf("dec.SetAnchor() error = %v", err)
	}

	hover := makeSolidRGBAFrame(size, bg, 2*time.Millisecond)
	fillFrameRect(hover, image.Rect(4, 4, 24, 24), subtleHover)

	// Default JPEG tolerance (8) suppresses 4-unit subtle hover deltas.
	lossyRes, err := enc.Encode(hover)
	if err != nil {
		t.Fatalf("Encode(hover) error = %v", err)
	}
	if lossyRes.Outcome != media.TileDiffUnchanged {
		t.Fatalf("Encode(hover) outcome = %v, want TileDiffUnchanged under default tolerance", lossyRes.Outcome)
	}

	// Exact lossless tolerance (0) detects subtle deltas and composites exact 4:4:4 RGBA pixels.
	exactRes, err := enc.EncodeWithTolerance(hover, 0)
	if err != nil {
		t.Fatalf("EncodeWithTolerance(hover, 0) error = %v", err)
	}
	if exactRes.Outcome != media.TileDiffEncoded || exactRes.DirtyTiles != 1 {
		t.Fatalf("EncodeWithTolerance(hover, 0) = (%v, dirty=%d), want (Encoded, 1)", exactRes.Outcome, exactRes.DirtyTiles)
	}
	decoded, err := dec.Decode(exactRes.Packet)
	if err != nil {
		t.Fatalf("dec.Decode() error = %v", err)
	}
	if !bytes.Equal(decoded.Data, hover.Data) {
		t.Fatal("decoded exact tile pixels do not match lossless source")
	}
}

func BenchmarkTileDiffEncodeSmallChange(b *testing.B) {
	size := image.Pt(1564, 840)
	bg := color.RGBA{R: 34, G: 34, B: 34, A: 255}
	fgA := color.RGBA{R: 220, G: 220, B: 220, A: 255}
	fgB := color.RGBA{R: 250, G: 120, B: 60, A: 255}

	anchor := makeSolidRGBAFrame(size, bg, time.Millisecond)
	frameA := makeSolidRGBAFrame(size, bg, 2*time.Millisecond)
	fillFrameRect(frameA, image.Rect(10, 10, 90, 50), fgA)
	frameB := makeSolidRGBAFrame(size, bg, 3*time.Millisecond)
	fillFrameRect(frameB, image.Rect(10, 10, 90, 50), fgB)

	enc := media.NewTileDiffEncoder(media.DefaultTileDiffConfig())
	if err := enc.SetAnchor(anchor); err != nil {
		b.Fatalf("SetAnchor() error = %v", err)
	}

	b.ResetTimer()
	for i := range b.N {
		f := frameA
		if i&1 == 1 {
			f = frameB
		}
		res, err := enc.Encode(f)
		if err != nil || res.Outcome != media.TileDiffEncoded {
			b.Fatalf("Encode() = (%+v, %v)", res, err)
		}
	}
}

