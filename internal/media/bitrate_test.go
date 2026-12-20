package media_test

import (
	"fmt"
	"image"
	"image/color"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/media"
)

func TestViewportBaseBitrateKbps(t *testing.T) {
	tests := []struct {
		name      string
		w, h      int
		wantMin   int
		wantMax   int
		wantExact int
	}{
		{name: "HD720p", w: 1280, h: 720, wantExact: 2500},
		{name: "SmallClampedMin", w: 320, h: 240, wantExact: 400},
		{name: "Medium800x440", w: 800, h: 440, wantMin: 850, wantMax: 1100},
		{name: "FullHD1080p", w: 1920, h: 1080, wantMin: 5000, wantMax: 6000},
		{name: "UHD4KClampedMax", w: 3840, h: 2160, wantExact: 6000},
		{name: "ZeroFallback", w: 0, h: 0, wantExact: 2500},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := media.ViewportBaseBitrateKbps(tc.w, tc.h)
			if tc.wantExact > 0 {
				if got != tc.wantExact {
					t.Fatalf("ViewportBaseBitrateKbps(%d, %d) = %d, want %d", tc.w, tc.h, got, tc.wantExact)
				}
				return
			}
			if got < tc.wantMin || got > tc.wantMax {
				t.Fatalf("ViewportBaseBitrateKbps(%d, %d) = %d, want in [%d, %d]", tc.w, tc.h, got, tc.wantMin, tc.wantMax)
			}
		})
	}
}

func TestBitrateControllerStepsDownOnSustainedCongestionAndRecoversSmoothly(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ctrl := media.NewBitrateController(media.BitrateConfig{
		MinKbps:           400,
		MaxKbps:           6000,
		CongestionSamples: 3,
		RecoverySamples:   4,
		StepDownCooldown:  1500 * time.Millisecond,
		StepUpCooldown:    4 * time.Second,
		SlowSendThreshold: 60 * time.Millisecond,
		Now:               func() time.Time { return now },
	}, 1280, 720)

	if got := ctrl.TargetKbps(); got != 2500 {
		t.Fatalf("initial TargetKbps() = %d, want 2500", got)
	}

	// Single brief spike must not thrash bitrate.
	now = now.Add(2 * time.Second)
	if _, changed := ctrl.Observe(media.SendObservation{
		Width: 1280, Height: 720, QueuedFrames: 3, QueueCapacity: 4, DroppedFrames: 1, SendDuration: 80 * time.Millisecond,
	}); changed {
		t.Fatal("single congested sample unexpectedly changed bitrate")
	}
	// Healthy sample resets congestion streak.
	if _, changed := ctrl.Observe(media.SendObservation{
		Width: 1280, Height: 720, QueuedFrames: 0, QueueCapacity: 4, SendDuration: 5 * time.Millisecond,
	}); changed {
		t.Fatal("healthy sample at baseline unexpectedly changed bitrate")
	}

	// Sustained congestion (3 samples) steps down smoothly.
	var steppedDown int
	var changed bool
	for range 3 {
		now = now.Add(50 * time.Millisecond)
		steppedDown, changed = ctrl.Observe(media.SendObservation{
			Width: 1280, Height: 720, QueuedFrames: 3, QueueCapacity: 4, DroppedFrames: 1, SendDuration: 10 * time.Millisecond,
		})
	}
	if !changed {
		t.Fatal("sustained congestion did not trigger bitrate step-down")
	}
	if steppedDown >= 2500 || steppedDown < 1500 {
		t.Fatalf("first step-down = %d kbps, want smooth reduction in [1500, 2500)", steppedDown)
	}

	// Continued congestion within cooldown must NOT step down again.
	for range 5 {
		now = now.Add(100 * time.Millisecond)
		if _, c := ctrl.Observe(media.SendObservation{
			Width: 1280, Height: 720, QueuedFrames: 4, QueueCapacity: 4, DroppedFrames: 2, SendDuration: 90 * time.Millisecond,
		}); c {
			t.Fatal("bitrate changed during step-down cooldown")
		}
	}

	// Repeated sustained congestion after cooldown drives smoothly down to MinKbps floor.
	prev := steppedDown
	for range 12 {
		now = now.Add(2 * time.Second)
		for range 3 {
			now = now.Add(33 * time.Millisecond)
			cur, c := ctrl.Observe(media.SendObservation{
				Width: 1280, Height: 720, QueuedFrames: 4, QueueCapacity: 4, DroppedFrames: 1,
			})
			if c {
				if cur >= prev || cur < 400 {
					t.Fatalf("invalid step-down %d -> %d (min 400)", prev, cur)
				}
				prev = cur
			}
		}
	}
	if got := ctrl.TargetKbps(); got != 400 {
		t.Fatalf("floored TargetKbps() = %d, want 400", got)
	}

	// Sustained healthy sending steps back up smoothly (with cooldown) toward baseline.
	prev = ctrl.TargetKbps()
	stepUps := 0
	for range 30 {
		now = now.Add(5 * time.Second)
		for range 4 {
			now = now.Add(33 * time.Millisecond)
			cur, c := ctrl.Observe(media.SendObservation{
				Width: 1280, Height: 720, QueuedFrames: 0, QueueCapacity: 4, SendDuration: 5 * time.Millisecond,
			})
			if c {
				if cur <= prev || cur > 2500 {
					t.Fatalf("invalid step-up %d -> %d (max 2500)", prev, cur)
				}
				prev = cur
				stepUps++
			}
		}
	}
	if stepUps < 2 {
		t.Fatalf("expected multiple smooth step-ups during recovery, got %d", stepUps)
	}
	if got := ctrl.TargetKbps(); got != 2500 {
		t.Fatalf("recovered TargetKbps() = %d, want 2500", got)
	}
}

func TestBitrateControllerAdaptsToViewportResize(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ctrl := media.NewBitrateController(media.BitrateConfig{
		CongestionSamples: 2,
		StepDownCooldown:  time.Second,
		Now:               func() time.Time { return now },
	}, 1280, 720)

	// Resize down immediately updates proportional target.
	smallTarget, changed := ctrl.Observe(media.SendObservation{
		Width: 640, Height: 480, QueuedFrames: 0, QueueCapacity: 4,
	})
	if !changed {
		t.Fatal("viewport shrink did not adjust bitrate")
	}
	wantSmall := media.ViewportBaseBitrateKbps(640, 480)
	if smallTarget != wantSmall {
		t.Fatalf("shrunk viewport bitrate = %d, want %d", smallTarget, wantSmall)
	}

	// Induce congestion, then resize up: new target should remain scaled below full 1080p base.
	now = now.Add(2 * time.Second)
	for range 2 {
		ctrl.Observe(media.SendObservation{Width: 640, Height: 480, DroppedFrames: 1})
	}
	largeTarget, changed := ctrl.Observe(media.SendObservation{
		Width: 1920, Height: 1080, QueuedFrames: 0, QueueCapacity: 4,
	})
	if !changed {
		t.Fatal("viewport grow did not adjust bitrate")
	}
	fullLarge := media.ViewportBaseBitrateKbps(1920, 1080)
	if largeTarget >= fullLarge || largeTarget <= smallTarget {
		t.Fatalf("congested large viewport target = %d, want between %d and %d", largeTarget, smallTarget, fullLarge)
	}
}

func TestFFmpegEncoderSetBitrateAndCooperationWithPLI(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real ffmpeg bitrate reconfiguration test in short mode")
	}
	realFFmpeg, err := media.DiscoverFFmpeg()
	if err != nil {
		t.Skipf("real ffmpeg unavailable: %v", err)
	}

	logFile := filepath.Join(t.TempDir(), "bitrate-calls.log")
	fakeBin := writeFakeFFmpeg(t, fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
exec %q "$@"
`, logFile, realFFmpeg))

	size := image.Pt(128, 96)
	enc, err := media.NewFFmpegEncoder(media.EncoderConfig{
		Codec:       media.CodecH264,
		Width:       size.X,
		Height:      size.Y,
		FPS:         30,
		BitrateKbps: 2000,
		FFmpegBin:   fakeBin,
		HWAccel:     media.HWAccelOff,
	})
	if err != nil {
		t.Fatalf("NewFFmpegEncoder() error = %v", err)
	}
	defer enc.Close()

	dec, err := media.NewFFmpegDecoder(media.DecoderConfig{Codec: media.CodecH264, FFmpegBin: realFFmpeg})
	if err != nil {
		t.Fatalf("NewFFmpegDecoder() error = %v", err)
	}
	defer dec.Close()

	red := color.RGBA{R: 220, G: 30, B: 40, A: 255}
	pkt1, err := enc.Encode(makeSolidFrame(size, red, 0))
	if err != nil {
		t.Fatalf("Encode(1) error = %v", err)
	}
	out1, err := dec.Decode(pkt1)
	if err != nil {
		t.Fatalf("Decode(1) error = %v", err)
	}
	assertFrameColor(t, out1, frameExpectation{size: size, color: red})

	// Step down bitrate and verify reconfiguration + clean decoding.
	var setter media.BitrateSetter = enc
	setter.SetBitrate(800)
	if got := enc.BitrateKbps(); got != 800 {
		t.Fatalf("BitrateKbps() = %d, want 800", got)
	}

	green := color.RGBA{R: 30, G: 210, B: 50, A: 255}
	pkt2, err := enc.Encode(makeSolidFrame(size, green, 33*time.Millisecond))
	if err != nil {
		t.Fatalf("Encode(2 after SetBitrate) error = %v", err)
	}
	if !pkt2.KeyFrame {
		t.Fatal("expected reconfigured bitrate packet to be a keyframe")
	}
	out2, err := dec.Decode(pkt2)
	if err != nil {
		t.Fatalf("Decode(2) error = %v", err)
	}
	assertFrameColor(t, out2, frameExpectation{size: size, color: green})

	// Combining SetBitrate + RequestKeyFrame emits a single self-contained keyframe for a fresh decoder.
	setter.SetBitrate(1400)
	enc.RequestKeyFrame()

	blue := color.RGBA{R: 30, G: 60, B: 220, A: 255}
	pkt3, err := enc.Encode(makeSolidFrame(size, blue, 66*time.Millisecond))
	if err != nil {
		t.Fatalf("Encode(3 after SetBitrate+PLI) error = %v", err)
	}
	if !pkt3.KeyFrame {
		t.Fatal("expected PLI+bitrate packet to be a keyframe")
	}

	freshDec, err := media.NewFFmpegDecoder(media.DecoderConfig{Codec: media.CodecH264, FFmpegBin: realFFmpeg})
	if err != nil {
		t.Fatalf("NewFFmpegDecoder(fresh) error = %v", err)
	}
	defer freshDec.Close()

	out3, err := freshDec.Decode(pkt3)
	if err != nil {
		t.Fatalf("fresh decoder Decode(3) error = %v", err)
	}
	assertFrameColor(t, out3, frameExpectation{size: size, color: blue})

	logged := readTestLog(t, logFile)
	for _, want := range []string{"-b:v 2000k", "-b:v 800k", "-b:v 1400k"} {
		if !strings.Contains(logged, want) {
			t.Fatalf("ffmpeg log missing %q:\n%s", want, logged)
		}
	}
}
