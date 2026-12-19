package media_test

import (
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/media"
)

func TestFFmpegEncoderH264AndVP8RoundTrip(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real ffmpeg roundtrip test in short mode")
	}

	for _, codec := range []media.Codec{media.CodecH264, media.CodecVP8} {
		t.Run(string(codec), func(t *testing.T) {
			enc, err := media.NewFFmpegEncoder(media.EncoderConfig{
				Codec:  codec,
				Width:  160,
				Height: 120,
				FPS:    30,
			})
			if err != nil {
				t.Fatalf("NewFFmpegEncoder(%s) error = %v", codec, err)
			}
			t.Cleanup(func() { _ = enc.Close() })

			dec, err := media.NewFFmpegDecoder(media.DecoderConfig{Codec: codec})
			if err != nil {
				t.Fatalf("NewFFmpegDecoder(%s) error = %v", codec, err)
			}
			t.Cleanup(func() { _ = dec.Close() })

			redIn := makeSolidFrame(160, 120, 220, 30, 40, 10*time.Millisecond)
			pkt1, err := enc.Encode(redIn)
			if err != nil {
				t.Fatalf("Encode(frame1) error = %v", err)
			}
			if !pkt1.KeyFrame || pkt1.Codec != codec || len(pkt1.Data) == 0 {
				t.Fatalf("unexpected frame1 packet: codec=%s key=%v len=%d", pkt1.Codec, pkt1.KeyFrame, len(pkt1.Data))
			}

			redOut, err := dec.Decode(pkt1)
			if err != nil {
				t.Fatalf("Decode(frame1) error = %v", err)
			}
			assertFrameColor(t, redOut, 160, 120, 220, 30, 40)

			greenIn := makeSolidFrame(160, 120, 30, 210, 50, 43*time.Millisecond)
			pkt2, err := enc.Encode(greenIn)
			if err != nil {
				t.Fatalf("Encode(frame2) error = %v", err)
			}

			greenOut, err := dec.Decode(pkt2)
			if err != nil {
				t.Fatalf("Decode(frame2) error = %v", err)
			}
			assertFrameColor(t, greenOut, 160, 120, 30, 210, 50)
		})
	}
}

func TestFFmpegEncoderReconfigureResolution(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real ffmpeg reconfigure test in short mode")
	}

	enc, err := media.NewFFmpegEncoder(media.EncoderConfig{
		Codec:  media.CodecH264,
		Width:  64,
		Height: 64,
		FPS:    30,
	})
	if err != nil {
		t.Fatalf("NewFFmpegEncoder() error = %v", err)
	}
	t.Cleanup(func() { _ = enc.Close() })

	dec, err := media.NewFFmpegDecoder(media.DecoderConfig{Codec: media.CodecH264})
	if err != nil {
		t.Fatalf("NewFFmpegDecoder() error = %v", err)
	}
	t.Cleanup(func() { _ = dec.Close() })

	pkt1, err := enc.Encode(makeSolidFrame(64, 64, 210, 40, 40, 0))
	if err != nil {
		t.Fatalf("Encode(64x64) error = %v", err)
	}
	out1, err := dec.Decode(pkt1)
	if err != nil {
		t.Fatalf("Decode(64x64) error = %v", err)
	}
	assertFrameColor(t, out1, 64, 64, 210, 40, 40)

	if err := enc.Reconfigure(128, 96); err != nil {
		t.Fatalf("Reconfigure(128, 96) error = %v", err)
	}

	pkt2, err := enc.Encode(makeSolidFrame(128, 96, 30, 60, 220, 33*time.Millisecond))
	if err != nil {
		t.Fatalf("Encode(128x96) error = %v", err)
	}
	out2, err := dec.Decode(pkt2)
	if err != nil {
		t.Fatalf("Decode(128x96) error = %v", err)
	}
	assertFrameColor(t, out2, 128, 96, 30, 60, 220)
}

func makeSolidFrame(width, height int, r, g, b uint8, ts time.Duration) *media.Frame {
	data := make([]byte, width*height*4)
	for i := 0; i < len(data); i += 4 {
		data[i] = r
		data[i+1] = g
		data[i+2] = b
		data[i+3] = 255
	}
	return &media.Frame{
		Width:     width,
		Height:    height,
		Stride:    width * 4,
		Format:    media.PixelFormatRGBA,
		Data:      data,
		Timestamp: ts,
	}
}

func assertFrameColor(t *testing.T, f *media.Frame, wantW, wantH int, wantR, wantG, wantB uint8) {
	t.Helper()
	if f.Width != wantW || f.Height != wantH || f.Format != media.PixelFormatRGBA {
		t.Fatalf("frame metadata = %dx%d %s, want %dx%d rgba", f.Width, f.Height, f.Format, wantW, wantH)
	}
	if len(f.Data) != wantW*wantH*4 {
		t.Fatalf("frame len = %d, want %d", len(f.Data), wantW*wantH*4)
	}
	idx := ((wantH/2)*wantW + (wantW / 2)) * 4
	gotR, gotG, gotB := f.Data[idx], f.Data[idx+1], f.Data[idx+2]
	if absDiff(gotR, wantR) > 30 || absDiff(gotG, wantG) > 30 || absDiff(gotB, wantB) > 30 {
		t.Fatalf("center pixel = (%d,%d,%d), want near (%d,%d,%d)", gotR, gotG, gotB, wantR, wantG, wantB)
	}
}

func absDiff(a, b uint8) int {
	if a > b {
		return int(a - b)
	}
	return int(b - a)
}
