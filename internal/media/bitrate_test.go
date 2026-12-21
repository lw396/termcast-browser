package media_test

import (
	"fmt"
	"image"
	"image/color"
	"path/filepath"
	"strings"
	"sync"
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
	for _, want := range []string{"-maxrate 2000k", "-maxrate 800k", "-maxrate 1400k"} {
		if !strings.Contains(logged, want) {
			t.Fatalf("ffmpeg log missing %q:\n%s", want, logged)
		}
	}
}

func TestParseQualityPresetAndViewportBitrate(t *testing.T) {
	validCases := []struct {
		raw  string
		want media.QualityPreset
	}{
		{raw: "", want: media.QualityBalanced},
		{raw: "auto", want: media.QualityAuto},
		{raw: "  AUTO ", want: media.QualityAuto},
		{raw: "balanced", want: media.QualityBalanced},
		{raw: "  LOW ", want: media.QualityLow},
		{raw: "High", want: media.QualityHigh},
	}
	for _, tc := range validCases {
		got, err := media.ParseQualityPreset(tc.raw)
		if err != nil {
			t.Fatalf("ParseQualityPreset(%q) error = %v", tc.raw, err)
		}
		if got != tc.want {
			t.Fatalf("ParseQualityPreset(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
	if _, err := media.ParseQualityPreset("ultra"); err == nil {
		t.Fatal("ParseQualityPreset(ultra) error = nil, want error")
	}

	bitrateCases := []struct {
		name    string
		w, h    int
		quality media.QualityPreset
		want    int
	}{
		{name: "Low720p", w: 1280, h: 720, quality: media.QualityLow, want: 1250},
		{name: "Balanced720p", w: 1280, h: 720, quality: media.QualityBalanced, want: 2500},
		{name: "High720p", w: 1280, h: 720, quality: media.QualityHigh, want: 4000},
		{name: "Auto720p", w: 1280, h: 720, quality: media.QualityAuto, want: 4000},
		{name: "LowMinClamp", w: 160, h: 120, quality: media.QualityLow, want: 300},
		{name: "BalancedMinClamp", w: 160, h: 120, quality: media.QualityBalanced, want: 400},
		{name: "HighMinClamp", w: 160, h: 120, quality: media.QualityHigh, want: 800},
		{name: "AutoMinClamp", w: 160, h: 120, quality: media.QualityAuto, want: 800},
		{name: "LowMaxClamp", w: 3840, h: 2160, quality: media.QualityLow, want: 2500},
		{name: "BalancedMaxClamp", w: 3840, h: 2160, quality: media.QualityBalanced, want: 6000},
		{name: "HighMaxClamp", w: 3840, h: 2160, quality: media.QualityHigh, want: 10000},
		{name: "AutoMaxClamp", w: 3840, h: 2160, quality: media.QualityAuto, want: 12000},
	}
	for _, tc := range bitrateCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := media.ViewportBaseBitrateKbpsForQuality(tc.w, tc.h, tc.quality); got != tc.want {
				t.Fatalf("ViewportBaseBitrateKbpsForQuality(%d, %d, %q) = %d, want %d", tc.w, tc.h, tc.quality, got, tc.want)
			}
		})
	}
}

func TestBitrateControllerQualityPresetsSetQualityAndConcurrency(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	readClock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	ctrl := media.NewBitrateController(media.BitrateConfig{
		Quality:           media.QualityLow,
		CongestionSamples: 2,
		StepDownCooldown:  time.Second,
		Now:               readClock,
	}, 1280, 720)

	if ctrl.Quality() != media.QualityLow || ctrl.TargetKbps() != 1250 {
		t.Fatalf("initial (quality=%q, target=%d), want (low, 1250)", ctrl.Quality(), ctrl.TargetKbps())
	}

	// Induce congestion under low preset, then switch to high: scale resets and high target/ceiling applies.
	advance(2 * time.Second)
	for range 2 {
		ctrl.Observe(media.SendObservation{Width: 1280, Height: 720, DroppedFrames: 1})
	}
	if ctrl.TargetKbps() >= 1250 {
		t.Fatalf("expected low congestion step-down below 1250, got %d", ctrl.TargetKbps())
	}

	target, changed := ctrl.SetQuality(media.QualityHigh)
	if !changed || target != 4000 || ctrl.Quality() != media.QualityHigh {
		t.Fatalf("SetQuality(high) = (%d, %v, q=%q), want (4000, true, high)", target, changed, ctrl.Quality())
	}
	if sameTarget, sameChanged := ctrl.SetQuality(media.QualityHigh); sameChanged || sameTarget != 4000 {
		t.Fatalf("redundant SetQuality(high) = (%d, %v), want (4000, false)", sameTarget, sameChanged)
	}
	if badTarget, badChanged := ctrl.SetQuality(media.QualityPreset("bogus")); badChanged || badTarget != 4000 || ctrl.Quality() != media.QualityHigh {
		t.Fatalf("invalid SetQuality(bogus) = (%d, %v, q=%q), want (4000, false, high)", badTarget, badChanged, ctrl.Quality())
	}

	// Viewport resize to 4K under high preset uses elevated 10000 kbps ceiling.
	uhdTarget, uhdChanged := ctrl.Observe(media.SendObservation{Width: 3840, Height: 2160})
	if !uhdChanged || uhdTarget != 10000 {
		t.Fatalf("4K under high preset = (%d, %v), want (10000, true)", uhdTarget, uhdChanged)
	}

	// Concurrent SetQuality / Observe / TargetKbps / Quality must be race-free.
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 200 {
			advance(20 * time.Millisecond)
			ctrl.Observe(media.SendObservation{
				Width:         1280 + (i%2)*640,
				Height:        720 + (i%2)*360,
				QueuedFrames:  i % 4,
				QueueCapacity: 4,
			})
		}
	})
	wg.Go(func() {
		presets := []media.QualityPreset{media.QualityLow, media.QualityBalanced, media.QualityHigh}
		for i := range 200 {
			ctrl.SetQuality(presets[i%len(presets)])
			_ = ctrl.TargetKbps()
			_ = ctrl.Quality()
		}
	})
	wg.Wait()
}

func TestBitrateControllerIgnoresEncoderRestartSpikesAndGraceWindow(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ctrl := media.NewBitrateController(media.BitrateConfig{
		CongestionSamples:  2,
		StepDownCooldown:   time.Second,
		SlowSendThreshold:  60 * time.Millisecond,
		RestartGracePeriod: time.Second,
		Now:                func() time.Time { return now },
	}, 1280, 720)

	// Repeated encoder restart frames with severe send/queue spikes must never trigger step-downs.
	for range 6 {
		now = now.Add(200 * time.Millisecond)
		if _, changed := ctrl.Observe(media.SendObservation{
			Width:            1280,
			Height:           720,
			SendDuration:     250 * time.Millisecond,
			QueuedFrames:     4,
			QueueCapacity:    4,
			DroppedFrames:    1,
			EncoderRestarted: true,
		}); changed {
			t.Fatalf("encoder restart spike unexpectedly changed bitrate to %d", ctrl.TargetKbps())
		}
	}

	// Spikes arriving inside the post-restart grace window must also be excluded from congestion.
	for range 4 {
		now = now.Add(150 * time.Millisecond)
		if _, changed := ctrl.Observe(media.SendObservation{
			Width:         1280,
			Height:        720,
			SendDuration:  180 * time.Millisecond,
			QueuedFrames:  4,
			QueueCapacity: 4,
			DroppedFrames: 1,
		}); changed {
			t.Fatalf("post-restart grace window spike unexpectedly changed bitrate to %d", ctrl.TargetKbps())
		}
	}
	if got := ctrl.TargetKbps(); got != 2500 {
		t.Fatalf("TargetKbps() during restart spikes = %d, want 2500", got)
	}

	// Once the grace window expires, genuine sustained congestion steps down normally.
	now = now.Add(2 * time.Second)
	var changed bool
	for range 2 {
		now = now.Add(50 * time.Millisecond)
		_, changed = ctrl.Observe(media.SendObservation{
			Width:         1280,
			Height:        720,
			SendDuration:  120 * time.Millisecond,
			QueuedFrames:  4,
			QueueCapacity: 4,
			DroppedFrames: 1,
		})
	}
	if !changed || ctrl.TargetKbps() >= 2500 {
		t.Fatalf("genuine congestion after grace window did not step down: changed=%v target=%d", changed, ctrl.TargetKbps())
	}
}

func TestBitrateControllerDampensMinorJitterAndOscillation(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ctrl := media.NewBitrateController(media.BitrateConfig{
		Now: func() time.Time { return now },
	}, 1280, 720)

	// Minor send jitter (<100ms) or brief 3-sample bursts must not trigger encoder restarts.
	for range 10 {
		now = now.Add(500 * time.Millisecond)
		if _, changed := ctrl.Observe(media.SendObservation{
			Width: 1280, Height: 720, SendDuration: 80 * time.Millisecond, QueuedFrames: 1, QueueCapacity: 16,
		}); changed {
			t.Fatalf("minor send jitter unexpectedly changed bitrate to %d", ctrl.TargetKbps())
		}
	}
	for range 3 {
		now = now.Add(50 * time.Millisecond)
		if _, changed := ctrl.Observe(media.SendObservation{
			Width: 1280, Height: 720, SendDuration: 150 * time.Millisecond, DroppedFrames: 1,
		}); changed {
			t.Fatalf("short 3-sample congestion burst unexpectedly changed bitrate to %d", ctrl.TargetKbps())
		}
	}

	// Genuine sustained congestion steps down with a meaningful delta.
	now = now.Add(4 * time.Second)
	changed := false
	for range 6 {
		now = now.Add(50 * time.Millisecond)
		if _, c := ctrl.Observe(media.SendObservation{
			Width: 1280, Height: 720, SendDuration: 150 * time.Millisecond, DroppedFrames: 1,
		}); c {
			changed = true
			break
		}
	}
	if !changed || ctrl.TargetKbps() >= 2500 {
		t.Fatalf("sustained congestion did not step down under default config: changed=%v target=%d", changed, ctrl.TargetKbps())
	}
	steppedDown := ctrl.TargetKbps()

	// Recover once after normal step-up cooldown.
	now = now.Add(9 * time.Second)
	recovered := false
	for range 20 {
		now = now.Add(50 * time.Millisecond)
		if _, c := ctrl.Observe(media.SendObservation{
			Width: 1280, Height: 720, SendDuration: 5 * time.Millisecond, QueuedFrames: 0, QueueCapacity: 16,
		}); c {
			recovered = true
			break
		}
	}
	if !recovered || ctrl.TargetKbps() <= steppedDown {
		t.Fatalf("expected recovery step-up above %d, got %d", steppedDown, ctrl.TargetKbps())
	}

	// Immediate congestion right after step-up causes step-down and backs off next step-up cooldown.
	now = now.Add(4 * time.Second)
	restepped := false
	for range 6 {
		now = now.Add(50 * time.Millisecond)
		if _, c := ctrl.Observe(media.SendObservation{
			Width: 1280, Height: 720, SendDuration: 150 * time.Millisecond, DroppedFrames: 1,
		}); c {
			restepped = true
			break
		}
	}
	if !restepped {
		t.Fatal("expected oscillation step-down on renewed congestion")
	}

	// After the base 8s cooldown, step-up must still be held back due to oscillation backoff.
	now = now.Add(9 * time.Second)
	for range 20 {
		now = now.Add(50 * time.Millisecond)
		if _, c := ctrl.Observe(media.SendObservation{
			Width: 1280, Height: 720, SendDuration: 5 * time.Millisecond, QueuedFrames: 0, QueueCapacity: 16,
		}); c {
			t.Fatal("bitrate stepped up too quickly after oscillation; expected backed-off cooldown")
		}
	}

	// Once the backed-off cooldown elapses, recovery resumes cleanly.
	now = now.Add(10 * time.Second)
	steppedBackUp := false
	for range 20 {
		now = now.Add(50 * time.Millisecond)
		if _, c := ctrl.Observe(media.SendObservation{
			Width: 1280, Height: 720, SendDuration: 5 * time.Millisecond, QueuedFrames: 0, QueueCapacity: 16,
		}); c {
			steppedBackUp = true
			break
		}
	}
	if !steppedBackUp {
		t.Fatal("expected bitrate recovery after backed-off cooldown elapsed")
	}
}

func TestBitrateControllerUpdateViewportArmsGraceWithoutFakeHealthySample(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ctrl := media.NewBitrateController(media.BitrateConfig{
		CongestionSamples:  2,
		StepDownCooldown:   time.Second,
		RestartGracePeriod: time.Second,
		Now:                func() time.Time { return now },
	}, 1280, 720)

	target, changed := ctrl.UpdateViewport(640, 480)
	if !changed || target != media.ViewportBaseBitrateKbps(640, 480) {
		t.Fatalf("UpdateViewport(640, 480) = (%d, %v), want (%d, true)", target, changed, media.ViewportBaseBitrateKbps(640, 480))
	}

	// Congestion spikes immediately after viewport resize must be ignored during restart grace.
	for range 3 {
		now = now.Add(100 * time.Millisecond)
		if _, c := ctrl.Observe(media.SendObservation{
			Width: 640, Height: 480, SendDuration: 200 * time.Millisecond, DroppedFrames: 1,
		}); c {
			t.Fatal("post-resize restart grace failed to ignore immediate spike")
		}
	}
}
