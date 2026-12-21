package media_test

import (
	"fmt"
	"image"
	"image/color"
	"strings"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/media"
)

func TestSelectEncoderPolicy(t *testing.T) {
	vaapiProbe := media.HWProbeResult{
		Codec:       media.CodecH264,
		Selected:    "h264_vaapi",
		VAAPIDevice: "/dev/dri/renderD128",
	}
	vtProbe := media.HWProbeResult{
		Codec:    media.CodecH264,
		Selected: "h264_videotoolbox",
	}
	noHWProbe := media.HWProbeResult{Codec: media.CodecH264}

	tests := []struct {
		name      string
		in        media.EncoderSelectionInput
		wantEnc   string
		wantDev   string
		wantHW    bool
		wantChrom media.ChromaSubsampling
	}{
		{
			name: "H264HighPrefersFullChromaOverAvailableHW",
			in: media.EncoderSelectionInput{
				Codec:   media.CodecH264,
				Quality: media.QualityHigh,
				HWAccel: media.HWAccelAuto,
				HWProbe: vaapiProbe,
			},
			wantEnc:   "libx264",
			wantHW:    false,
			wantChrom: media.Chroma444,
		},
		{
			name: "H264HighFallsBackToHWOnlyWhenSWFailed",
			in: media.EncoderSelectionInput{
				Codec:    media.CodecH264,
				Quality:  media.QualityHigh,
				HWAccel:  media.HWAccelAuto,
				HWProbe:  vaapiProbe,
				SWFailed: true,
			},
			wantEnc:   "h264_vaapi",
			wantDev:   "/dev/dri/renderD128",
			wantHW:    true,
			wantChrom: media.Chroma420,
		},
		{
			name: "H264BalancedPrefersVerifiedHW",
			in: media.EncoderSelectionInput{
				Codec:   media.CodecH264,
				Quality: media.QualityBalanced,
				HWAccel: media.HWAccelAuto,
				HWProbe: vtProbe,
			},
			wantEnc:   "h264_videotoolbox",
			wantHW:    true,
			wantChrom: media.Chroma420,
		},
		{
			name: "H264LowPrefersVerifiedHW",
			in: media.EncoderSelectionInput{
				Codec:   media.CodecH264,
				Quality: media.QualityLow,
				HWAccel: media.HWAccelAuto,
				HWProbe: vaapiProbe,
			},
			wantEnc:   "h264_vaapi",
			wantDev:   "/dev/dri/renderD128",
			wantHW:    true,
			wantChrom: media.Chroma420,
		},
		{
			name: "H264BalancedFallsBackToSWWhenNoHW",
			in: media.EncoderSelectionInput{
				Codec:   media.CodecH264,
				Quality: media.QualityBalanced,
				HWAccel: media.HWAccelAuto,
				HWProbe: noHWProbe,
			},
			wantEnc:   "libx264",
			wantHW:    false,
			wantChrom: media.Chroma444,
		},
		{
			name: "H264LowStaysOnSWAfterHWFailure",
			in: media.EncoderSelectionInput{
				Codec:    media.CodecH264,
				Quality:  media.QualityLow,
				HWAccel:  media.HWAccelAuto,
				HWProbe:  vaapiProbe,
				HWFailed: true,
			},
			wantEnc:   "libx264",
			wantHW:    false,
			wantChrom: media.Chroma444,
		},
		{
			name: "H264HWAccelOffAlwaysUsesSoftware444",
			in: media.EncoderSelectionInput{
				Codec:   media.CodecH264,
				Quality: media.QualityBalanced,
				HWAccel: media.HWAccelOff,
				HWProbe: vaapiProbe,
			},
			wantEnc:   "libx264",
			wantHW:    false,
			wantChrom: media.Chroma444,
		},
		{
			name: "VP8AlwaysUsesSoftware420",
			in: media.EncoderSelectionInput{
				Codec:   media.CodecVP8,
				Quality: media.QualityHigh,
				HWAccel: media.HWAccelAuto,
				HWProbe: vaapiProbe,
			},
			wantEnc:   "libvpx",
			wantHW:    false,
			wantChrom: media.Chroma420,
		},
		{
			name: "RawUsesNoSubsampling",
			in: media.EncoderSelectionInput{
				Codec:   media.CodecRaw,
				Quality: media.QualityHigh,
				HWAccel: media.HWAccelAuto,
			},
			wantEnc:   "raw",
			wantHW:    false,
			wantChrom: media.ChromaNone,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := media.SelectEncoder(tc.in)
			if got.Encoder != tc.wantEnc || got.VAAPIDevice != tc.wantDev || got.UsingHW != tc.wantHW || got.Chroma != tc.wantChrom {
				t.Fatalf("SelectEncoder() = %+v, want {Encoder:%q VAAPIDevice:%q UsingHW:%v Chroma:%q}",
					got, tc.wantEnc, tc.wantDev, tc.wantHW, tc.wantChrom)
			}
		})
	}
}

func TestShouldProbeHardware(t *testing.T) {
	tests := []struct {
		codec   media.Codec
		hwMode  media.HWAccelMode
		quality media.QualityPreset
		want    bool
	}{
		{media.CodecH264, media.HWAccelAuto, media.QualityHigh, false},
		{media.CodecH264, media.HWAccelAuto, media.QualityAuto, false},
		{media.CodecH264, media.HWAccelAuto, media.QualityBalanced, true},
		{media.CodecH264, media.HWAccelAuto, media.QualityLow, true},
		{media.CodecH264, media.HWAccelOff, media.QualityBalanced, false},
		{media.CodecVP8, media.HWAccelAuto, media.QualityBalanced, false},
		{media.CodecRaw, media.HWAccelAuto, media.QualityBalanced, false},
	}
	for _, tc := range tests {
		if got := media.ShouldProbeHardware(tc.codec, tc.hwMode, tc.quality); got != tc.want {
			t.Errorf("ShouldProbeHardware(%q, %q, %q) = %v, want %v", tc.codec, tc.hwMode, tc.quality, got, tc.want)
		}
	}
}

func TestChromaForEncoder(t *testing.T) {
	tests := []struct {
		enc  string
		want media.ChromaSubsampling
	}{
		{"libx264", media.Chroma444},
		{"h264_nvenc", media.Chroma420},
		{"h264_vaapi", media.Chroma420},
		{"h264_videotoolbox", media.Chroma420},
		{"libvpx", media.Chroma420},
		{"raw", media.ChromaNone},
		{"", media.ChromaNone},
	}
	for _, tc := range tests {
		if got := media.ChromaForEncoder(tc.enc); got != tc.want {
			t.Errorf("ChromaForEncoder(%q) = %q, want %q", tc.enc, got, tc.want)
		}
	}
}

func TestFFmpegEncoderHighQualityPrefersFullChromaOverAvailableHW(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real ffmpeg policy test in short mode")
	}
	realFFmpeg, err := media.DiscoverFFmpeg()
	if err != nil {
		t.Skipf("real ffmpeg unavailable: %v", err)
	}

	logFile, fakeBin := writeHWCapableFFmpegShim(t, realFFmpeg, false)
	size := image.Pt(128, 96)
	enc, err := media.NewFFmpegEncoder(media.EncoderConfig{
		Codec:     media.CodecH264,
		Width:     size.X,
		Height:    size.Y,
		FPS:       30,
		Quality:   media.QualityHigh,
		FFmpegBin: fakeBin,
		HWAccel:   media.HWAccelAuto,
	})
	if err != nil {
		t.Fatalf("NewFFmpegEncoder(high) error = %v", err)
	}
	defer enc.Close()

	if enc.ActiveEncoder() != "libx264" || enc.ActiveChroma() != media.Chroma444 {
		t.Fatalf("high quality active = (%q, %q), want (libx264, 4:4:4)", enc.ActiveEncoder(), enc.ActiveChroma())
	}

	dec, err := media.NewFFmpegDecoder(media.DecoderConfig{Codec: media.CodecH264, FFmpegBin: realFFmpeg})
	if err != nil {
		t.Fatalf("NewFFmpegDecoder() error = %v", err)
	}
	defer dec.Close()

	red := color.RGBA{R: 220, G: 30, B: 40, A: 255}
	pkt, err := enc.Encode(makeSolidFrame(size, red, 0))
	if err != nil {
		t.Fatalf("Encode() error = %v", err)
	}
	out, err := dec.Decode(pkt)
	if err != nil {
		t.Fatalf("Decode() error = %v", err)
	}
	assertFrameColor(t, out, frameExpectation{size: size, color: red})

	logged := readTestLog(t, logFile)
	if !strings.Contains(logged, "-c:v libx264") || !strings.Contains(logged, "-pix_fmt yuv444p") {
		t.Fatalf("expected libx264 yuv444p invocation, log:\n%s", logged)
	}
	if strings.Contains(logged, "-c:v h264_") {
		t.Fatalf("high quality must not probe/select 4:2:0 HW encoder when libx264 succeeds, log:\n%s", logged)
	}
}

func TestFFmpegEncoderLiveQualitySwitchingBetweenHighAndBalanced(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real ffmpeg live quality switch test in short mode")
	}
	realFFmpeg, err := media.DiscoverFFmpeg()
	if err != nil {
		t.Skipf("real ffmpeg unavailable: %v", err)
	}

	logFile, fakeBin := writeHWCapableFFmpegShim(t, realFFmpeg, false)
	size := image.Pt(128, 96)
	enc, err := media.NewFFmpegEncoder(media.EncoderConfig{
		Codec:     media.CodecH264,
		Width:     size.X,
		Height:    size.Y,
		FPS:       30,
		Quality:   media.QualityHigh,
		FFmpegBin: fakeBin,
		HWAccel:   media.HWAccelAuto,
	})
	if err != nil {
		t.Fatalf("NewFFmpegEncoder(high) error = %v", err)
	}
	defer enc.Close()

	dec, err := media.NewFFmpegDecoder(media.DecoderConfig{Codec: media.CodecH264, FFmpegBin: realFFmpeg})
	if err != nil {
		t.Fatalf("NewFFmpegDecoder() error = %v", err)
	}
	defer dec.Close()

	// 1. Start in high quality -> libx264 4:4:4.
	red := color.RGBA{R: 220, G: 30, B: 40, A: 255}
	pkt1, err := enc.Encode(makeSolidFrame(size, red, 0))
	if err != nil {
		t.Fatalf("Encode(high1) error = %v", err)
	}
	out1, err := dec.Decode(pkt1)
	if err != nil {
		t.Fatalf("Decode(high1) error = %v", err)
	}
	assertFrameColor(t, out1, frameExpectation{size: size, color: red})

	// 2. Switch to balanced -> lazily probes HW once and switches to 4:2:0 HW encoder.
	var setter media.QualitySetter = enc
	setter.SetQuality(media.QualityBalanced)
	if enc.ActiveEncoder() == "libx264" || enc.ActiveChroma() != media.Chroma420 {
		t.Fatalf("balanced active = (%q, %q), want (hw, 4:2:0)", enc.ActiveEncoder(), enc.ActiveChroma())
	}
	hwEnc := enc.ActiveEncoder()

	green := color.RGBA{R: 30, G: 210, B: 50, A: 255}
	pkt2, err := enc.Encode(makeSolidFrame(size, green, 33*time.Millisecond))
	if err != nil {
		t.Fatalf("Encode(balanced) error = %v", err)
	}
	if !pkt2.KeyFrame {
		t.Fatal("expected keyframe after encoder policy switch to balanced")
	}
	out2, err := dec.Decode(pkt2)
	if err != nil {
		t.Fatalf("Decode(balanced) error = %v", err)
	}
	assertFrameColor(t, out2, frameExpectation{size: size, color: green})

	// 3. Switch back to high -> libx264 4:4:4.
	setter.SetQuality(media.QualityHigh)
	if enc.ActiveEncoder() != "libx264" || enc.ActiveChroma() != media.Chroma444 {
		t.Fatalf("high2 active = (%q, %q), want (libx264, 4:4:4)", enc.ActiveEncoder(), enc.ActiveChroma())
	}
	blue := color.RGBA{R: 30, G: 60, B: 220, A: 255}
	pkt3, err := enc.Encode(makeSolidFrame(size, blue, 66*time.Millisecond))
	if err != nil {
		t.Fatalf("Encode(high2) error = %v", err)
	}
	if !pkt3.KeyFrame {
		t.Fatal("expected keyframe after encoder policy switch back to high")
	}
	out3, err := dec.Decode(pkt3)
	if err != nil {
		t.Fatalf("Decode(high2) error = %v", err)
	}
	assertFrameColor(t, out3, frameExpectation{size: size, color: blue})

	// 4. Switch to low -> reuses cached HW probe without re-probing.
	setter.SetQuality(media.QualityLow)
	if enc.ActiveEncoder() != hwEnc || enc.ActiveChroma() != media.Chroma420 {
		t.Fatalf("low active = (%q, %q), want (%q, 4:2:0)", enc.ActiveEncoder(), enc.ActiveChroma(), hwEnc)
	}
	pkt4, err := enc.Encode(makeSolidFrame(size, red, 100*time.Millisecond))
	if err != nil {
		t.Fatalf("Encode(low) error = %v", err)
	}
	out4, err := dec.Decode(pkt4)
	if err != nil {
		t.Fatalf("Decode(low) error = %v", err)
	}
	assertFrameColor(t, out4, frameExpectation{size: size, color: red})

	logged := readTestLog(t, logFile)
	if probes := strings.Count(logged, "-frames:v 1"); probes != 1 {
		t.Fatalf("HW probe count = %d, want 1 (cached across preset switches), log:\n%s", probes, logged)
	}
}

func TestFFmpegEncoderHighQualityFallsBackToHWWhenSoftwareUnavailable(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real ffmpeg sw-unavailable fallback test in short mode")
	}
	realFFmpeg, err := media.DiscoverFFmpeg()
	if err != nil {
		t.Skipf("real ffmpeg unavailable: %v", err)
	}

	_, fakeBin := writeHWCapableFFmpegShim(t, realFFmpeg, true)
	oddSize := image.Pt(141, 97)
	enc, err := media.NewFFmpegEncoder(media.EncoderConfig{
		Codec:     media.CodecH264,
		Width:     oddSize.X,
		Height:    oddSize.Y,
		FPS:       30,
		Quality:   media.QualityHigh,
		FFmpegBin: fakeBin,
		HWAccel:   media.HWAccelAuto,
	})
	if err != nil {
		t.Fatalf("NewFFmpegEncoder(high, sw-unavailable) error = %v", err)
	}
	defer enc.Close()

	dec, err := media.NewFFmpegDecoder(media.DecoderConfig{Codec: media.CodecH264, FFmpegBin: realFFmpeg})
	if err != nil {
		t.Fatalf("NewFFmpegDecoder() error = %v", err)
	}
	defer dec.Close()

	green := color.RGBA{R: 30, G: 200, B: 60, A: 255}
	pkt, err := enc.Encode(makeSolidFrame(oddSize, green, 0))
	if err != nil {
		t.Fatalf("Encode() with unavailable libx264 error = %v", err)
	}
	if enc.ActiveEncoder() == "libx264" || enc.ActiveChroma() != media.Chroma420 {
		t.Fatalf("fallback active = (%q, %q), want (hw, 4:2:0)", enc.ActiveEncoder(), enc.ActiveChroma())
	}
	out, err := dec.Decode(pkt)
	if err != nil {
		t.Fatalf("Decode() error = %v", err)
	}
	assertFrameColor(t, out, frameExpectation{size: image.Pt(140, 96), color: green})
}

func TestFFmpegEncoderRuntimeHWFailureStaysSoftwareAcrossPresetSwitches(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real ffmpeg hw-crash preset test in short mode")
	}
	realFFmpeg, err := media.DiscoverFFmpeg()
	if err != nil {
		t.Skipf("real ffmpeg unavailable: %v", err)
	}

	fakeBin := writeFakeFFmpeg(t, fmt.Sprintf(`#!/bin/sh
case " $* " in
  *" -c:v h264_nvenc "*|*" -c:v h264_videotoolbox "*)
    case " $* " in
      *" -frames:v 1 "*)
        exec %q -hide_banner -loglevel error -f rawvideo -pix_fmt rgba -s 160x128 -r 30 -i pipe:0 -frames:v 1 -c:v libx264 -preset ultrafast -tune zerolatency -pix_fmt yuv420p -flush_packets 1 -f flv pipe:1
        ;;
      *)
        head -c 49152 | %q -hide_banner -loglevel error -f rawvideo -pix_fmt rgba -s 128x96 -r 30 -i pipe:0 -frames:v 1 -c:v libx264 -preset ultrafast -tune zerolatency -pix_fmt yuv420p -flush_packets 1 -f flv pipe:1
        exit $?
        ;;
    esac
    ;;
esac
exec %q "$@"
`, realFFmpeg, realFFmpeg, realFFmpeg))

	size := image.Pt(128, 96)
	enc, err := media.NewFFmpegEncoder(media.EncoderConfig{
		Codec:     media.CodecH264,
		Width:     size.X,
		Height:    size.Y,
		FPS:       30,
		Quality:   media.QualityBalanced,
		FFmpegBin: fakeBin,
		HWAccel:   media.HWAccelAuto,
	})
	if err != nil {
		t.Fatalf("NewFFmpegEncoder() error = %v", err)
	}
	defer enc.Close()

	if enc.ActiveChroma() != media.Chroma420 {
		t.Fatalf("initial chroma = %q, want 4:2:0", enc.ActiveChroma())
	}
	red := color.RGBA{R: 220, G: 30, B: 40, A: 255}
	if _, err := enc.Encode(makeSolidFrame(size, red, 0)); err != nil {
		t.Fatalf("Encode(1) error = %v", err)
	}
	if _, err := enc.Encode(makeSolidFrame(size, red, 33*time.Millisecond)); err != nil {
		t.Fatalf("Encode(2 fallback) error = %v", err)
	}
	if enc.ActiveEncoder() != "libx264" || enc.ActiveChroma() != media.Chroma444 {
		t.Fatalf("after HW crash active = (%q, %q), want (libx264, 4:4:4)", enc.ActiveEncoder(), enc.ActiveChroma())
	}

	enc.SetQuality(media.QualityLow)
	if enc.ActiveEncoder() != "libx264" || enc.ActiveChroma() != media.Chroma444 {
		t.Fatalf("after SetQuality(low) post-crash active = (%q, %q), want (libx264, 4:4:4)", enc.ActiveEncoder(), enc.ActiveChroma())
	}
}

func TestRawEncoderActiveChromaIsEmpty(t *testing.T) {
	enc := media.NewRawEncoder()
	var provider media.ActiveChromaProvider = enc
	if got := provider.ActiveChroma(); got != media.ChromaNone {
		t.Fatalf("RawEncoder.ActiveChroma() = %q, want empty", got)
	}
}

func TestFFmpegEncoderApplyEncoderProfileVBVAndLazyHWFallback(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real ffmpeg encoder profile test in short mode")
	}
	realFFmpeg, err := media.DiscoverFFmpeg()
	if err != nil {
		t.Skipf("real ffmpeg unavailable: %v", err)
	}

	logFile, fakeBin := writeHWCapableFFmpegShim(t, realFFmpeg, false)
	size := image.Pt(128, 96)
	enc, err := media.NewFFmpegEncoder(media.EncoderConfig{
		Codec:     media.CodecH264,
		Width:     size.X,
		Height:    size.Y,
		FPS:       30,
		Quality:   media.QualityAuto,
		FFmpegBin: fakeBin,
		HWAccel:   media.HWAccelAuto,
	})
	if err != nil {
		t.Fatalf("NewFFmpegEncoder(auto) error = %v", err)
	}
	defer enc.Close()

	if enc.ActiveEncoder() != "libx264" || enc.ActiveChroma() != media.Chroma420 {
		t.Fatalf("initial auto encoder = (%q, %q), want (libx264, 4:2:0) before first feedback", enc.ActiveEncoder(), enc.ActiveChroma())
	}

	var setter media.EncoderProfileSetter = enc
	ultra := media.EncoderProfile{
		Tier:             media.TierUltra,
		BitrateKbps:      16000,
		PreferFullChroma: true,
		CRF:              16,
		VBVBufMultiplier: 3.0,
	}
	setter.ApplyEncoderProfile(ultra)

	red := color.RGBA{R: 220, G: 30, B: 40, A: 255}
	if _, err := enc.Encode(makeSolidFrame(size, red, 0)); err != nil {
		t.Fatalf("Encode(ultra1) error = %v", err)
	}
	restartsAfterUltra := enc.RestartCount()

	// Re-applying identical profile must cause zero extra ffmpeg restarts.
	setter.ApplyEncoderProfile(ultra)
	if _, err := enc.Encode(makeSolidFrame(size, red, 33*time.Millisecond)); err != nil {
		t.Fatalf("Encode(ultra2) error = %v", err)
	}
	if enc.RestartCount() != restartsAfterUltra {
		t.Fatalf("redundant ApplyEncoderProfile restarted ffmpeg: got %d, want %d", enc.RestartCount(), restartsAfterUltra)
	}

	// Stepping down to 4:2:0 balanced profile lazily probes HW and uses 2x VBV headroom.
	balanced := media.EncoderProfile{
		Tier:             media.TierBalanced,
		BitrateKbps:      4000,
		PreferFullChroma: false,
		CRF:              22,
		VBVBufMultiplier: 2.0,
	}
	setter.ApplyEncoderProfile(balanced)
	if enc.ActiveEncoder() == "libx264" || enc.ActiveChroma() != media.Chroma420 {
		t.Fatalf("after balanced profile active = (%q, %q), want (hw, 4:2:0)", enc.ActiveEncoder(), enc.ActiveChroma())
	}
	if _, err := enc.Encode(makeSolidFrame(size, red, 66*time.Millisecond)); err != nil {
		t.Fatalf("Encode(balanced) error = %v", err)
	}

	// Stepping back up to ultra restores libx264 4:4:4.
	setter.ApplyEncoderProfile(ultra)
	if enc.ActiveEncoder() != "libx264" || enc.ActiveChroma() != media.Chroma444 {
		t.Fatalf("after restore ultra active = (%q, %q), want (libx264, 4:4:4)", enc.ActiveEncoder(), enc.ActiveChroma())
	}

	logged := readTestLog(t, logFile)
	for _, want := range []string{"-c:v libx264", "-pix_fmt yuv444p", "-crf 16", "-maxrate 16000k", "-bufsize 48000k", "-bufsize 8000k"} {
		if !strings.Contains(logged, want) {
			t.Fatalf("ffmpeg args missing %q:\n%s", want, logged)
		}
	}
	if probes := strings.Count(logged, "-frames:v 1"); probes != 1 {
		t.Fatalf("HW probe count = %d, want 1", probes)
	}
}

func writeHWCapableFFmpegShim(t *testing.T, realFFmpeg string, failSoftware bool) (string, string) {
	t.Helper()
	logFile := t.TempDir() + "/policy-ffmpeg.log"
	swBlock := ""
	if failSoftware {
		swBlock = `
  *" -c:v libx264 "*)
    echo "Unknown encoder 'libx264'" >&2
    exit 1
    ;;`
	}
	script := fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
case " $* " in%s
  *" -c:v h264_nvenc "*|*" -c:v h264_videotoolbox "*)
    size="128x96"
    prev=""
    for arg in "$@"; do
      if [ "$prev" = "-s" ]; then
        size="$arg"
      fi
      prev="$arg"
    done
    case " $* " in
      *" -frames:v 1 "*)
        exec %q -hide_banner -loglevel error -f rawvideo -pix_fmt rgba -s "$size" -r 30 -i pipe:0 -frames:v 1 -c:v libx264 -preset ultrafast -tune zerolatency -pix_fmt yuv420p -flush_packets 1 -f flv pipe:1
        ;;
      *)
        exec %q -hide_banner -loglevel error -f rawvideo -pix_fmt rgba -s "$size" -r 30 -i pipe:0 -c:v libx264 -preset ultrafast -tune zerolatency -pix_fmt yuv420p -flush_packets 1 -f flv pipe:1
        ;;
    esac
    ;;
esac
exec %q "$@"
`, logFile, swBlock, realFFmpeg, realFFmpeg, realFFmpeg)
	return logFile, writeFakeFFmpeg(t, script)
}
