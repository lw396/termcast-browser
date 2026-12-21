package media_test

import (
	"errors"
	"image"
	"image/color"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/media"
)

func TestFFmpegDecoderValidationAndClose(t *testing.T) {
	if _, err := media.NewFFmpegDecoder(media.DecoderConfig{Codec: media.Codec("unknown")}); err == nil {
		t.Fatal("NewFFmpegDecoder(unknown) error = nil, want error")
	}

	dec, err := media.NewFFmpegDecoder(media.DecoderConfig{Codec: media.CodecVP8})
	if err != nil {
		t.Fatalf("NewFFmpegDecoder(vp8) error = %v", err)
	}
	if _, err := dec.Decode(nil); err == nil {
		t.Fatal("Decode(nil) error = nil, want error")
	}
	if _, err := dec.Decode(&media.EncodedPacket{Codec: media.CodecVP8}); err == nil {
		t.Fatal("Decode(empty) error = nil, want error")
	}
	if err := dec.Close(); err != nil {
		t.Fatalf("first Close() error = %v", err)
	}
	if err := dec.Close(); err != nil {
		t.Fatalf("second Close() error = %v", err)
	}
}

func TestFFmpegDecoderAwaitsKeyFrameAfterDroppedHeader(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real ffmpeg keyframe recovery test in short mode")
	}

	size := image.Pt(64, 64)
	enc, dec := newTestCodecPair(t, media.CodecH264, size)

	red := color.RGBA{R: 220, G: 30, B: 40, A: 255}
	green := color.RGBA{R: 30, G: 210, B: 50, A: 255}

	if _, err := enc.Encode(makeSolidFrame(size, red, 0)); err != nil {
		t.Fatalf("Encode(dropped frame1) error = %v", err)
	}
	deltaPkt, err := enc.Encode(makeSolidFrame(size, red, 33*time.Millisecond))
	if err != nil {
		t.Fatalf("Encode(delta) error = %v", err)
	}
	if deltaPkt.KeyFrame {
		t.Fatal("expected frame 2 to be a delta packet")
	}
	if _, err := dec.Decode(deltaPkt); !errors.Is(err, media.ErrAwaitingKeyFrame) {
		t.Fatalf("Decode(headerless delta) error = %v, want ErrAwaitingKeyFrame", err)
	}

	var keyPkt *media.EncodedPacket
	for i := range 125 {
		pkt, err := enc.Encode(makeSolidFrame(size, green, time.Duration(i+2)*33*time.Millisecond))
		if err != nil {
			t.Fatalf("Encode(frame %d) error = %v", i+3, err)
		}
		if pkt.KeyFrame {
			keyPkt = pkt
			break
		}
	}
	if keyPkt == nil {
		t.Fatal("encoder did not emit a recovery keyframe within GOP window")
	}

	out, err := dec.Decode(keyPkt)
	if err != nil {
		t.Fatalf("Decode(recovery keyframe) error = %v", err)
	}
	assertFrameColor(t, out, frameExpectation{size: size, color: green})
}

func TestFFmpegDecoderMultiGOPAndResolutionChange(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real ffmpeg multi-GOP test in short mode")
	}

	for _, codec := range []media.Codec{media.CodecH264, media.CodecVP8} {
		t.Run(string(codec), func(t *testing.T) {
			verifyMultiGOPCodec(t, codec)
		})
	}
}

func verifyMultiGOPCodec(t *testing.T, codec media.Codec) {
	t.Helper()
	enc, dec := newTestCodecPair(t, codec, image.Pt(64, 64))
	palette := []color.RGBA{
		{R: 220, G: 30, B: 40, A: 255},
		{R: 30, G: 210, B: 50, A: 255},
		{R: 30, G: 60, B: 220, A: 255},
	}

	keyCount := 0
	for i := range 35 {
		c := palette[i%len(palette)]
		pkt, err := enc.Encode(makeSolidFrame(image.Pt(64, 64), c, time.Duration(i)*33*time.Millisecond))
		if err != nil {
			t.Fatalf("Encode(%d) error = %v", i, err)
		}
		if pkt.KeyFrame {
			keyCount++
		}
		out, err := dec.Decode(pkt)
		if err != nil {
			t.Fatalf("Decode(%d) error = %v", i, err)
		}
		if i == 0 || pkt.KeyFrame {
			assertFrameColor(t, out, frameExpectation{size: image.Pt(64, 64), color: c})
		}
	}
	if keyCount < 2 {
		t.Fatalf("expected >= 2 keyframes across 35 frames, got %d", keyCount)
	}

	blue := color.RGBA{R: 25, G: 65, B: 225, A: 255}
	pkt, err := enc.Encode(makeSolidFrame(image.Pt(96, 80), blue, 4*time.Second))
	if err != nil {
		t.Fatalf("Encode(resized) error = %v", err)
	}
	out, err := dec.Decode(pkt)
	if err != nil {
		t.Fatalf("Decode(resized) error = %v", err)
	}
	assertFrameColor(t, out, frameExpectation{size: image.Pt(96, 80), color: blue})
}
