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

	// Simulate packet 1 (with stream header) being dropped before reaching the decoder.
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

	// Subsequent GOP keyframe carries the cached stream header and recovers decoding.
	var keyPkt *media.EncodedPacket
	for i := range 35 {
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
