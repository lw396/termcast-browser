package media_test

import (
	"errors"
	"image"
	"image/color"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/media"
)

type frameExpectation struct {
	size  image.Point
	color color.RGBA
}

func TestFFmpegEncoderH264AndVP8RoundTrip(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real ffmpeg roundtrip test in short mode")
	}

	size := image.Pt(160, 120)
	for _, codec := range []media.Codec{media.CodecH264, media.CodecVP8} {
		t.Run(string(codec), func(t *testing.T) {
			enc, dec := newTestCodecPair(t, codec, size)

			red := color.RGBA{R: 220, G: 30, B: 40, A: 255}
			pkt1, err := enc.Encode(makeSolidFrame(size, red, 10*time.Millisecond))
			if err != nil {
				t.Fatalf("Encode(frame1) error = %v", err)
			}
			if !pkt1.KeyFrame || pkt1.Codec != codec || len(pkt1.Data) == 0 {
				t.Fatalf("unexpected frame1 packet: codec=%s key=%v len=%d", pkt1.Codec, pkt1.KeyFrame, len(pkt1.Data))
			}

			out1, err := dec.Decode(pkt1)
			if err != nil {
				t.Fatalf("Decode(frame1) error = %v", err)
			}
			assertFrameColor(t, out1, frameExpectation{size: size, color: red})

			green := color.RGBA{R: 30, G: 210, B: 50, A: 255}
			pkt2, err := enc.Encode(makeSolidFrame(size, green, 43*time.Millisecond))
			if err != nil {
				t.Fatalf("Encode(frame2) error = %v", err)
			}
			out2, err := dec.Decode(pkt2)
			if err != nil {
				t.Fatalf("Decode(frame2) error = %v", err)
			}
			assertFrameColor(t, out2, frameExpectation{size: size, color: green})
		})
	}
}

func TestFFmpegEncoderReconfigureResolution(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real ffmpeg reconfigure test in short mode")
	}

	small := image.Pt(64, 64)
	large := image.Pt(128, 96)
	enc, dec := newTestCodecPair(t, media.CodecH264, small)

	red := color.RGBA{R: 210, G: 40, B: 40, A: 255}
	pkt1, err := enc.Encode(makeSolidFrame(small, red, 0))
	if err != nil {
		t.Fatalf("Encode(64x64) error = %v", err)
	}
	out1, err := dec.Decode(pkt1)
	if err != nil {
		t.Fatalf("Decode(64x64) error = %v", err)
	}
	assertFrameColor(t, out1, frameExpectation{size: small, color: red})

	blue := color.RGBA{R: 30, G: 60, B: 220, A: 255}
	pkt2, err := enc.Encode(makeSolidFrame(large, blue, 33*time.Millisecond))
	if err != nil {
		t.Fatalf("Encode(128x96) error = %v", err)
	}
	out2, err := dec.Decode(pkt2)
	if err != nil {
		t.Fatalf("Decode(128x96) error = %v", err)
	}
	assertFrameColor(t, out2, frameExpectation{size: large, color: blue})
}

func TestFFmpegEncoderRequestKeyFrame(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real ffmpeg keyframe test in short mode")
	}

	size := image.Pt(128, 96)
	for _, codec := range []media.Codec{media.CodecH264, media.CodecVP8} {
		t.Run(string(codec), func(t *testing.T) {
			enc, err := media.NewFFmpegEncoder(media.EncoderConfig{
				Codec:  codec,
				Width:  size.X,
				Height: size.Y,
				FPS:    30,
			})
			if err != nil {
				t.Fatalf("NewFFmpegEncoder(%s) error = %v", codec, err)
			}
			defer enc.Close()

			var requester media.KeyFrameRequester = enc
			red := color.RGBA{R: 220, G: 30, B: 40, A: 255}
			if _, err := enc.Encode(makeSolidFrame(size, red, 0)); err != nil {
				t.Fatalf("Encode(1) error = %v", err)
			}

			// Second frame is normally a delta frame; a fresh decoder awaits a keyframe.
			delta, err := enc.Encode(makeSolidFrame(size, red, 33*time.Millisecond))
			if err != nil {
				t.Fatalf("Encode(2) error = %v", err)
			}
			freshDec, err := media.NewFFmpegDecoder(media.DecoderConfig{Codec: codec})
			if err != nil {
				t.Fatalf("NewFFmpegDecoder(%s) error = %v", codec, err)
			}
			defer freshDec.Close()

			if delta.KeyFrame {
				t.Fatal("expected second frame before RequestKeyFrame to be a delta frame")
			}
			if _, err := freshDec.Decode(delta); !errors.Is(err, media.ErrAwaitingKeyFrame) {
				t.Fatalf("fresh decoder Decode(delta) error = %v, want ErrAwaitingKeyFrame", err)
			}

			// RequestKeyFrame forces the next frame to be a self-contained keyframe with stream header.
			requester.RequestKeyFrame()
			green := color.RGBA{R: 30, G: 210, B: 50, A: 255}
			forced, err := enc.Encode(makeSolidFrame(size, green, 66*time.Millisecond))
			if err != nil {
				t.Fatalf("Encode(forced keyframe) error = %v", err)
			}
			if !forced.KeyFrame {
				t.Fatal("expected forced frame to be a keyframe")
			}

			out, err := freshDec.Decode(forced)
			if err != nil {
				t.Fatalf("fresh decoder Decode(forced keyframe) error = %v", err)
			}
			assertFrameColor(t, out, frameExpectation{size: size, color: green})
		})
	}
}

func TestFFmpegEncoderRestartCountAndRevertedBitrateNoRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real ffmpeg restart count test in short mode")
	}

	size := image.Pt(128, 96)
	enc, err := media.NewFFmpegEncoder(media.EncoderConfig{
		Codec:       media.CodecH264,
		Width:       size.X,
		Height:      size.Y,
		FPS:         30,
		BitrateKbps: 2000,
		HWAccel:     media.HWAccelOff,
	})
	if err != nil {
		t.Fatalf("NewFFmpegEncoder() error = %v", err)
	}
	defer enc.Close()

	var counter media.RestartCounter = enc
	if got := counter.RestartCount(); got != 1 {
		t.Fatalf("initial RestartCount() = %d, want 1", got)
	}

	red := color.RGBA{R: 220, G: 30, B: 40, A: 255}
	if _, err := enc.Encode(makeSolidFrame(size, red, 0)); err != nil {
		t.Fatalf("Encode(1) error = %v", err)
	}
	if _, err := enc.Encode(makeSolidFrame(size, red, 33*time.Millisecond)); err != nil {
		t.Fatalf("Encode(2) error = %v", err)
	}
	if got := counter.RestartCount(); got != 1 {
		t.Fatalf("RestartCount() after steady encode = %d, want 1", got)
	}

	// Changing bitrate and reverting back to active bitrate before Encode must not restart ffmpeg.
	enc.SetBitrate(800)
	enc.SetBitrate(2000)
	pkt3, err := enc.Encode(makeSolidFrame(size, red, 66*time.Millisecond))
	if err != nil {
		t.Fatalf("Encode(3 after reverted bitrate) error = %v", err)
	}
	if pkt3.KeyFrame {
		t.Fatal("reverted bitrate unexpectedly forced encoder restart/keyframe")
	}
	if got := counter.RestartCount(); got != 1 {
		t.Fatalf("RestartCount() after reverted bitrate = %d, want 1", got)
	}

	// RequestKeyFrame increments RestartCount once.
	enc.RequestKeyFrame()
	if _, err := enc.Encode(makeSolidFrame(size, red, 99*time.Millisecond)); err != nil {
		t.Fatalf("Encode(4 after PLI) error = %v", err)
	}
	if got := counter.RestartCount(); got != 2 {
		t.Fatalf("RestartCount() after PLI = %d, want 2", got)
	}

	// Distinct SetBitrate increments RestartCount once.
	enc.SetBitrate(1000)
	if _, err := enc.Encode(makeSolidFrame(size, red, 132*time.Millisecond)); err != nil {
		t.Fatalf("Encode(5 after SetBitrate) error = %v", err)
	}
	if got := counter.RestartCount(); got != 3 {
		t.Fatalf("RestartCount() after SetBitrate = %d, want 3", got)
	}
}

func newTestCodecPair(t *testing.T, codec media.Codec, size image.Point) (*media.FFmpegEncoder, *media.FFmpegDecoder) {
	t.Helper()
	enc, err := media.NewFFmpegEncoder(media.EncoderConfig{
		Codec:  codec,
		Width:  size.X,
		Height: size.Y,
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
	return enc, dec
}

func makeSolidFrame(size image.Point, c color.RGBA, ts time.Duration) *media.Frame {
	data := make([]byte, size.X*size.Y*4)
	for i := 0; i < len(data); i += 4 {
		data[i] = c.R
		data[i+1] = c.G
		data[i+2] = c.B
		data[i+3] = 255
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

func assertFrameColor(t *testing.T, f *media.Frame, want frameExpectation) {
	t.Helper()
	if f.Width != want.size.X || f.Height != want.size.Y || f.Format != media.PixelFormatRGBA {
		t.Fatalf("frame metadata = %dx%d %s, want %dx%d rgba", f.Width, f.Height, f.Format, want.size.X, want.size.Y)
	}
	if len(f.Data) != want.size.X*want.size.Y*4 {
		t.Fatalf("frame len = %d, want %d", len(f.Data), want.size.X*want.size.Y*4)
	}
	idx := ((want.size.Y/2)*want.size.X + (want.size.X / 2)) * 4
	got := color.RGBA{R: f.Data[idx], G: f.Data[idx+1], B: f.Data[idx+2], A: f.Data[idx+3]}
	if absDiff(got.R, want.color.R) > 30 || absDiff(got.G, want.color.G) > 30 || absDiff(got.B, want.color.B) > 30 {
		t.Fatalf("center pixel = (%d,%d,%d), want near (%d,%d,%d)",
			got.R, got.G, got.B, want.color.R, want.color.G, want.color.B)
	}
}

func absDiff(a, b uint8) int {
	if a > b {
		return int(a - b)
	}
	return int(b - a)
}

func TestFFmpegEncoderPrewarmAvoidsRestartOnNextKeyFrame(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real ffmpeg prewarm test in short mode")
	}

	size := image.Pt(128, 96)
	enc, err := media.NewFFmpegEncoder(media.EncoderConfig{
		Codec:       media.CodecH264,
		Width:       size.X,
		Height:      size.Y,
		FPS:         30,
		BitrateKbps: 2000,
		HWAccel:     media.HWAccelOff,
	})
	if err != nil {
		t.Fatalf("NewFFmpegEncoder() error = %v", err)
	}
	defer enc.Close()

	red := color.RGBA{R: 220, G: 30, B: 40, A: 255}
	green := color.RGBA{R: 30, G: 210, B: 60, A: 255}
	if _, err := enc.Encode(makeSolidFrame(size, red, 0)); err != nil {
		t.Fatalf("Encode(1) error = %v", err)
	}

	enc.PrewarmKeyFrame()
	deadline := time.Now().Add(2 * time.Second)
	for enc.RestartCount() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := enc.RestartCount(); got != 2 {
		t.Fatalf("RestartCount() after prewarm = %d, want 2", got)
	}

	// Requesting a keyframe after prewarm must reuse the ready process without restarting again.
	enc.RequestKeyFrame()
	pkt, err := enc.Encode(makeSolidFrame(size, green, 33*time.Millisecond))
	if err != nil {
		t.Fatalf("Encode(after prewarm) error = %v", err)
	}
	if !pkt.KeyFrame {
		t.Fatal("expected prewarmed encode to emit a keyframe")
	}
	if got := enc.RestartCount(); got != 2 {
		t.Fatalf("RestartCount() after prewarmed Encode = %d, want 2 (no extra restart)", got)
	}
}

