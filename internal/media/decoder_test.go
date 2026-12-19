package media_test

import (
	"testing"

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
