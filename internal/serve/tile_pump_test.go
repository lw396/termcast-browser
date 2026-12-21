package serve

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/transport"
)

func makeServeSolidRGBA(w, h int, c color.RGBA) []byte {
	data := make([]byte, w*h*4)
	for i := 0; i < len(data); i += 4 {
		data[i] = c.R
		data[i+1] = c.G
		data[i+2] = c.B
		data[i+3] = c.A
	}
	return data
}

func paintServeRect(data []byte, w int, rect image.Rectangle, c color.RGBA) {
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		for x := rect.Min.X; x < rect.Max.X; x++ {
			off := (y*w + x) * 4
			data[off] = c.R
			data[off+1] = c.G
			data[off+2] = c.B
			data[off+3] = c.A
		}
	}
}

func encodeServeSolidPNG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	copy(img.Pix, makeServeSolidRGBA(w, h, c))
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode() error = %v", err)
	}
	return buf.Bytes()
}

func TestPumpCapturedFramesTileDiffBypassAndVideoModeSwitch(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	sess := &stubVideoSession{sentCh: make(chan struct{}, 16)}
	enc := &countingLossyEncoder{}
	frames := make(chan chrome.CapturedFrame)
	keyReqs := make(chan struct{})

	done := make(chan error, 1)
	go func() {
		done <- pumpCapturedFrames(ctx, framePump{
			sess:             sess,
			frames:           frames,
			enc:              enc,
			keyFrameRequests: keyReqs,
			tileDiff:         true,
		})
	}()

	bg := color.RGBA{R: 30, G: 60, B: 90, A: 255}
	spot := color.RGBA{R: 230, G: 25, B: 75, A: 255}
	full := color.RGBA{R: 245, G: 130, B: 49, A: 255}
	pngBytes := encodeServeSolidPNG(t, 128, 128, bg)

	// 1. Initial motion frame before any PNG anchor goes through video encoder.
	frames <- chrome.CapturedFrame{Width: 128, Height: 128, Data: makeServeSolidRGBA(128, 128, bg), Timestamp: 10 * time.Millisecond}
	<-sess.sentCh
	if got := enc.encodeCalls.Load(); got != 1 {
		t.Fatalf("encodeCalls after initial motion = %d, want 1", got)
	}

	// 2. Idle lossless PNG frame establishes synchronized anchor without calling video encoder.
	frames <- chrome.CapturedFrame{Width: 128, Height: 128, PNG: pngBytes, Timestamp: 20 * time.Millisecond}
	<-sess.sentCh
	if got := enc.encodeCalls.Load(); got != 1 {
		t.Fatalf("encodeCalls after PNG anchor = %d, want 1", got)
	}

	// 3. Localized change (1 of 4 tiles = 25% <= 35%) transmits CodecTile and bypasses video encoder.
	small := makeServeSolidRGBA(128, 128, bg)
	paintServeRect(small, 128, image.Rect(8, 8, 24, 24), spot)
	frames <- chrome.CapturedFrame{Width: 128, Height: 128, Data: small, Timestamp: 30 * time.Millisecond}
	<-sess.sentCh
	if got := enc.encodeCalls.Load(); got != 1 {
		t.Fatalf("localized update called lossy encoder (encodeCalls=%d), want 1", got)
	}

	// 4. Large-area motion (>35%) switches cleanly back to video encoder with a fresh keyframe.
	frames <- chrome.CapturedFrame{Width: 128, Height: 128, Data: makeServeSolidRGBA(128, 128, full), Timestamp: 40 * time.Millisecond}
	<-sess.sentCh
	if got := enc.encodeCalls.Load(); got != 2 {
		t.Fatalf("encodeCalls after large motion = %d, want 2", got)
	}
	if got := enc.keyFrameReqs.Load(); got != 1 {
		t.Fatalf("keyFrameReqs on tile->video switch = %d, want 1", got)
	}

	// 5. Subsequent small update while unanchored continues on video until next PNG anchor.
	frames <- chrome.CapturedFrame{Width: 128, Height: 128, Data: small, Timestamp: 50 * time.Millisecond}
	<-sess.sentCh
	if got := enc.encodeCalls.Load(); got != 3 {
		t.Fatalf("encodeCalls while unanchored = %d, want 3", got)
	}

	close(frames)
	if err := <-done; err != nil {
		t.Fatalf("pumpCapturedFrames() error = %v", err)
	}

	sess.mu.Lock()
	sent := append([]transport.VideoPacket(nil), sess.sent...)
	sess.mu.Unlock()
	if len(sent) != 5 {
		t.Fatalf("sent %d packets, want 5", len(sent))
	}
	if sent[0].Codec != string(media.CodecH264) ||
		sent[1].Codec != string(media.CodecPNG) ||
		sent[2].Codec != string(media.CodecTile) ||
		sent[3].Codec != string(media.CodecH264) || !sent[3].KeyFrame ||
		sent[4].Codec != string(media.CodecH264) {
		t.Fatalf("unexpected packet sequence: [%s, %s, %s, %s(key=%v), %s]",
			sent[0].Codec, sent[1].Codec, sent[2].Codec, sent[3].Codec, sent[3].KeyFrame, sent[4].Codec)
	}

	// Verify Viewer MixedDecoderWithTileDiff decodes PNG + Tile cleanly into exact pixels.
	dec := media.NewMixedDecoderWithTileDiff(media.NewRawDecoder())
	t.Cleanup(func() { _ = dec.Close() })
	if _, err := dec.Decode(&media.EncodedPacket{Codec: media.CodecPNG, Data: sent[1].Data, KeyFrame: true}); err != nil {
		t.Fatalf("Decode(png) error = %v", err)
	}
	gotTile, err := dec.Decode(&media.EncodedPacket{Codec: media.CodecTile, Data: sent[2].Data})
	if err != nil {
		t.Fatalf("Decode(tile) error = %v", err)
	}
	if !bytes.Equal(gotTile.Data, small) {
		t.Fatal("decoded tile packet from pump did not match exact RGBA pixels")
	}
}

func TestPumpCapturedFramesTileDiffPLIRecoversWithFullKeyFrame(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	sess := &stubVideoSession{sentCh: make(chan struct{}, 8)}
	enc := &countingLossyEncoder{}
	frames := make(chan chrome.CapturedFrame)
	pliReqs := make(chan struct{})

	done := make(chan error, 1)
	go func() {
		done <- pumpCapturedFrames(ctx, framePump{
			sess:        sess,
			frames:      frames,
			enc:         enc,
			pliRequests: pliReqs,
			tileDiff:    true,
		})
	}()

	bg := color.RGBA{R: 10, G: 20, B: 30, A: 255}
	spot := color.RGBA{R: 250, G: 250, B: 0, A: 255}
	frames <- chrome.CapturedFrame{Width: 128, Height: 128, PNG: encodeServeSolidPNG(t, 128, 128, bg), Timestamp: 10 * time.Millisecond}
	<-sess.sentCh

	small := makeServeSolidRGBA(128, 128, bg)
	paintServeRect(small, 128, image.Rect(0, 0, 20, 20), spot)
	frames <- chrome.CapturedFrame{Width: 128, Height: 128, Data: small, Timestamp: 20 * time.Millisecond}
	<-sess.sentCh

	// PLI while in tile mode invalidates tile anchor and sends a full video keyframe.
	pliReqs <- struct{}{}
	<-sess.sentCh

	close(frames)
	if err := <-done; err != nil {
		t.Fatalf("pumpCapturedFrames() error = %v", err)
	}

	sess.mu.Lock()
	sent := append([]transport.VideoPacket(nil), sess.sent...)
	sess.mu.Unlock()
	if len(sent) != 3 {
		t.Fatalf("sent %d packets, want 3", len(sent))
	}
	if sent[2].Codec != string(media.CodecH264) || !sent[2].KeyFrame {
		t.Fatalf("PLI recovery packet = {Codec:%q KeyFrame:%v}, want h264 keyframe", sent[2].Codec, sent[2].KeyFrame)
	}
}
