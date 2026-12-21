package media_test

import (
	"fmt"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/media"
)

func TestParseHWAccelMode(t *testing.T) {
	tests := []struct {
		in      string
		want    media.HWAccelMode
		wantErr bool
	}{
		{in: "", want: media.HWAccelAuto},
		{in: "auto", want: media.HWAccelAuto},
		{in: " AUTO ", want: media.HWAccelAuto},
		{in: "off", want: media.HWAccelOff},
		{in: "OFF", want: media.HWAccelOff},
		{in: "force", wantErr: true},
		{in: "nvenc", wantErr: true},
	}

	for _, tc := range tests {
		got, err := media.ParseHWAccelMode(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseHWAccelMode(%q) error = nil, want error", tc.in)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseHWAccelMode(%q) unexpected error = %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseHWAccelMode(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestProbeHardwareEncoderPlatformCandidatesAndFallback(t *testing.T) {
	t.Run("DarwinCandidates", func(t *testing.T) {
		logFile := filepath.Join(t.TempDir(), "calls.log")
		fakeBin := writeFakeFFmpeg(t, fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
echo "videotoolbox unavailable" >&2
exit 1
`, logFile))

		res := media.ProbeHardwareEncoder(t.Context(), media.HWProbeOptions{
			FFmpegBin: fakeBin,
			Codec:     media.CodecH264,
			GOOS:      "darwin",
		})
		if res.Selected != "" {
			t.Fatalf("Selected = %q, want empty on probe failure", res.Selected)
		}
		if len(res.Candidates) != 1 || res.Candidates[0].Encoder != "h264_videotoolbox" || res.Candidates[0].Available {
			t.Fatalf("Candidates = %+v, want [h264_videotoolbox available=false]", res.Candidates)
		}
		if res.SoftwareEncoder() != "libx264" {
			t.Fatalf("SoftwareEncoder() = %q, want libx264", res.SoftwareEncoder())
		}
		logged := readTestLog(t, logFile)
		if !strings.Contains(logged, "-c:v h264_videotoolbox") {
			t.Fatalf("expected videotoolbox probe invocation, got:\n%s", logged)
		}
	})

	t.Run("LinuxFirstFailsSecondSucceeds", func(t *testing.T) {
		if testing.Short() {
			t.Skip("skipping real ffmpeg delegate probe test in short mode")
		}
		realFFmpeg, err := media.DiscoverFFmpeg()
		if err != nil {
			t.Skipf("real ffmpeg unavailable: %v", err)
		}

		logFile := filepath.Join(t.TempDir(), "calls.log")
		fakeBin := writeFakeFFmpeg(t, fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
case " $* " in
  *" -c:v h264_nvenc "*)
    echo "Cannot load libcuda.so.1" >&2
    exit 1
    ;;
  *" -c:v h264_vaapi "*)
    exec %q -hide_banner -loglevel error -f rawvideo -pix_fmt rgba -s 160x128 -r 30 -i pipe:0 -frames:v 1 -c:v libx264 -preset ultrafast -tune zerolatency -pix_fmt yuv420p -flush_packets 1 -f flv pipe:1
    ;;
esac
exit 1
`, logFile, realFFmpeg))

		res := media.ProbeHardwareEncoder(t.Context(), media.HWProbeOptions{
			FFmpegBin: fakeBin,
			Codec:     media.CodecH264,
			GOOS:      "linux",
		})
		if res.Selected != "h264_vaapi" {
			t.Fatalf("Selected = %q, want h264_vaapi (candidates=%+v)", res.Selected, res.Candidates)
		}
		if len(res.Candidates) != 2 || res.Candidates[0].Encoder != "h264_nvenc" || res.Candidates[0].Available {
			t.Fatalf("unexpected candidates: %+v", res.Candidates)
		}
		if res.Candidates[1].Encoder != "h264_vaapi" || !res.Candidates[1].Available {
			t.Fatalf("unexpected second candidate: %+v", res.Candidates[1])
		}
	})

	t.Run("VP8UsesSoftwareOnly", func(t *testing.T) {
		logFile := filepath.Join(t.TempDir(), "calls.log")
		fakeBin := writeFakeFFmpeg(t, fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
exit 1
`, logFile))

		res := media.ProbeHardwareEncoder(t.Context(), media.HWProbeOptions{
			FFmpegBin: fakeBin,
			Codec:     media.CodecVP8,
			GOOS:      "linux",
		})
		if res.Selected != "" || len(res.Candidates) != 0 {
			t.Fatalf("VP8 probe = %+v, want empty candidates and selection", res)
		}
		if res.SoftwareEncoder() != "libvpx" {
			t.Fatalf("SoftwareEncoder() = %q, want libvpx", res.SoftwareEncoder())
		}
		if _, err := os.Stat(logFile); !os.IsNotExist(err) {
			t.Fatalf("VP8 probe should not invoke ffmpeg, log=%q", readTestLog(t, logFile))
		}
	})
}

func writeFakeFFmpeg(t *testing.T, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-ffmpeg")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile(%s) error = %v", path, err)
	}
	return path
}

func readTestLog(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s) error = %v", path, err)
	}
	return string(data)
}

func TestFFmpegEncoderHWAccelProbeFallbackAndOffMode(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real ffmpeg delegate test in short mode")
	}
	realFFmpeg, err := media.DiscoverFFmpeg()
	if err != nil {
		t.Skipf("real ffmpeg unavailable: %v", err)
	}

	t.Run("AutoProbeFailsFallsBackToSoftware", func(t *testing.T) {
		logFile := filepath.Join(t.TempDir(), "calls.log")
		fakeBin := writeFakeFFmpeg(t, fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
case " $* " in
  *" -c:v h264_nvenc "*|*" -c:v h264_vaapi "*|*" -c:v h264_videotoolbox "*)
    echo "hardware encoder unavailable" >&2
    exit 1
    ;;
esac
exec %q "$@"
`, logFile, realFFmpeg))

		size := image.Pt(128, 96)
		enc, err := media.NewFFmpegEncoder(media.EncoderConfig{
			Codec:     media.CodecH264,
			Width:     size.X,
			Height:    size.Y,
			FPS:       30,
			FFmpegBin: fakeBin,
			HWAccel:   media.HWAccelAuto,
		})
		if err != nil {
			t.Fatalf("NewFFmpegEncoder(auto) error = %v", err)
		}
		defer enc.Close()

		if enc.ActiveEncoder() != "libx264" {
			t.Fatalf("ActiveEncoder() = %q, want libx264", enc.ActiveEncoder())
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
		if !strings.Contains(logged, "-c:v h264_") {
			t.Fatalf("expected hardware probe attempt in log, got:\n%s", logged)
		}
		if !strings.Contains(logged, "-c:v libx264") {
			t.Fatalf("expected libx264 fallback in log, got:\n%s", logged)
		}
	})

	t.Run("OffModeSkipsHardwareProbe", func(t *testing.T) {
		logFile := filepath.Join(t.TempDir(), "calls.log")
		fakeBin := writeFakeFFmpeg(t, fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
case " $* " in
  *" -c:v h264_nvenc "*|*" -c:v h264_vaapi "*|*" -c:v h264_videotoolbox "*)
    echo "unexpected hw probe in off mode" >&2
    exit 99
    ;;
esac
exec %q "$@"
`, logFile, realFFmpeg))

		size := image.Pt(128, 96)
		enc, err := media.NewFFmpegEncoder(media.EncoderConfig{
			Codec:     media.CodecH264,
			Width:     size.X,
			Height:    size.Y,
			FPS:       30,
			FFmpegBin: fakeBin,
			HWAccel:   media.HWAccelOff,
		})
		if err != nil {
			t.Fatalf("NewFFmpegEncoder(off) error = %v", err)
		}
		defer enc.Close()

		if enc.ActiveEncoder() != "libx264" {
			t.Fatalf("ActiveEncoder() = %q, want libx264", enc.ActiveEncoder())
		}
		if _, err := enc.Encode(makeSolidFrame(size, color.RGBA{R: 40, G: 180, B: 60, A: 255}, 0)); err != nil {
			t.Fatalf("Encode() error = %v", err)
		}
		logged := readTestLog(t, logFile)
		if strings.Contains(logged, "-c:v h264_") {
			t.Fatalf("HWAccelOff must not probe hardware encoders, log:\n%s", logged)
		}
	})

	t.Run("InvalidModeRejected", func(t *testing.T) {
		_, err := media.NewFFmpegEncoder(media.EncoderConfig{
			Codec:     media.CodecH264,
			FFmpegBin: realFFmpeg,
			HWAccel:   media.HWAccelMode("bogus"),
		})
		if err == nil {
			t.Fatal("NewFFmpegEncoder(bogus) error = nil, want error")
		}
	})
}

func TestFFmpegEncoderRuntimeHardwareCrashFallsBackToSoftwareWithoutBreakingStream(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real ffmpeg runtime fallback test in short mode")
	}
	realFFmpeg, err := media.DiscoverFFmpeg()
	if err != nil {
		t.Skipf("real ffmpeg unavailable: %v", err)
	}

	// Fake script simulates a hardware encoder that passes the 1-frame probe (-frames:v 1),
	// encodes 1 real frame, and then crashes (exits after 1 frame) on the 2nd real frame.
	fakeBin := writeFakeFFmpeg(t, fmt.Sprintf(`#!/bin/sh
case " $* " in
  *" -c:v h264_nvenc "*|*" -c:v h264_videotoolbox "*)
    case " $* " in
      *" -frames:v 1 "*)
        exec %q -hide_banner -loglevel error -f rawvideo -pix_fmt rgba -s 160x128 -r 30 -i pipe:0 -frames:v 1 -c:v libx264 -preset ultrafast -tune zerolatency -pix_fmt yuv420p -flush_packets 1 -f flv pipe:1
        ;;
      *)
        # Succeed for 1 streaming frame, then exit to simulate a mid-stream hardware crash on frame 2.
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
		FFmpegBin: fakeBin,
		HWAccel:   media.HWAccelAuto,
	})
	if err != nil {
		t.Fatalf("NewFFmpegEncoder() error = %v", err)
	}
	defer enc.Close()

	if enc.ActiveEncoder() == "libx264" {
		t.Fatalf("ActiveEncoder() = %q before crash, want simulated hardware encoder", enc.ActiveEncoder())
	}

	dec, err := media.NewFFmpegDecoder(media.DecoderConfig{Codec: media.CodecH264, FFmpegBin: realFFmpeg})
	if err != nil {
		t.Fatalf("NewFFmpegDecoder() error = %v", err)
	}
	defer dec.Close()

	// Frame 1 succeeds on the hardware encoder.
	red := color.RGBA{R: 220, G: 30, B: 40, A: 255}
	pkt1, err := enc.Encode(makeSolidFrame(size, red, 0))
	if err != nil {
		t.Fatalf("Encode(frame1) error = %v", err)
	}
	out1, err := dec.Decode(pkt1)
	if err != nil {
		t.Fatalf("Decode(frame1) error = %v", err)
	}
	assertFrameColor(t, out1, frameExpectation{size: size, color: red})

	// Frame 2 hits EOF/broken pipe from crashed hardware process and must transparently fall back to libx264.
	green := color.RGBA{R: 30, G: 210, B: 50, A: 255}
	pkt2, err := enc.Encode(makeSolidFrame(size, green, 33*time.Millisecond))
	if err != nil {
		t.Fatalf("Encode(frame2 after hw crash) error = %v", err)
	}
	if !pkt2.KeyFrame {
		t.Fatal("fallback packet after hardware crash should be a keyframe")
	}
	if enc.ActiveEncoder() != "libx264" {
		t.Fatalf("ActiveEncoder() = %q after runtime crash, want libx264", enc.ActiveEncoder())
	}

	out2, err := dec.Decode(pkt2)
	if err != nil {
		t.Fatalf("Decode(frame2 fallback) error = %v", err)
	}
	assertFrameColor(t, out2, frameExpectation{size: size, color: green})

	// Frame 3 continues smoothly on software encoder.
	blue := color.RGBA{R: 30, G: 60, B: 220, A: 255}
	pkt3, err := enc.Encode(makeSolidFrame(size, blue, 66*time.Millisecond))
	if err != nil {
		t.Fatalf("Encode(frame3) error = %v", err)
	}
	out3, err := dec.Decode(pkt3)
	if err != nil {
		t.Fatalf("Decode(frame3) error = %v", err)
	}
	assertFrameColor(t, out3, frameExpectation{size: size, color: blue})
}

func TestFFmpegEncoderSoftwareH264UsesYUV444P(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real ffmpeg yuv444p test in short mode")
	}
	realFFmpeg, err := media.DiscoverFFmpeg()
	if err != nil {
		t.Skipf("real ffmpeg unavailable: %v", err)
	}

	logFile := filepath.Join(t.TempDir(), "calls.log")
	wrapper := writeFakeFFmpeg(t, fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
exec %q "$@"
`, logFile, realFFmpeg))

	size := image.Pt(141, 97)
	enc, err := media.NewFFmpegEncoder(media.EncoderConfig{
		Codec:     media.CodecH264,
		Width:     size.X,
		Height:    size.Y,
		FPS:       30,
		FFmpegBin: wrapper,
		HWAccel:   media.HWAccelOff,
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

	blue := color.RGBA{R: 15, G: 120, B: 170, A: 255}
	pkt, err := enc.Encode(makeSolidFrame(size, blue, 0))
	if err != nil {
		t.Fatalf("Encode() error = %v", err)
	}
	out, err := dec.Decode(pkt)
	if err != nil {
		t.Fatalf("Decode() error = %v", err)
	}
	assertFrameColor(t, out, frameExpectation{size: size, color: blue})

	logBytes, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("ReadFile(log) error = %v", err)
	}
	logged := string(logBytes)
	for _, want := range []string{"-c:v libx264", "-preset superfast", "-pix_fmt yuv444p", "-crf ", "-maxrate ", "-bufsize ", "-g 120"} {
		if !strings.Contains(logged, want) {
			t.Fatalf("expected %q in software H.264 args, log:\n%s", want, logged)
		}
	}
}

func TestSoftwareH264ScaleFilterPreventsUltraHiDPIVBVUnderflow(t *testing.T) {
	// Low bitrate on 3552x1762 (6.26 MP) must scale down to prevent x264 VBV-underflow gray bars.
	lowLog := filepath.Join(t.TempDir(), "low.log")
	lowShim := writeFakeFFmpeg(t, fmt.Sprintf("#!/bin/sh\necho \"$@\" >> %q\nsleep 5\n", lowLog))
	lowEnc, err := media.NewFFmpegEncoder(media.EncoderConfig{
		Codec:       media.CodecH264,
		Width:       3552,
		Height:      1762,
		FPS:         30,
		BitrateKbps: 1400,
		Quality:     media.QualityAuto,
		FFmpegBin:   lowShim,
		HWAccel:     media.HWAccelOff,
	})
	if err != nil {
		t.Fatalf("NewFFmpegEncoder(low) error = %v", err)
	}
	lowArgs := waitFileNonEmpty(t, lowLog)
	_ = lowEnc.Close()
	if !strings.Contains(lowArgs, "-vf scale=") || !strings.Contains(lowArgs, "-pix_fmt yuv420p") {
		t.Fatalf("expected -vf scale= and yuv420p for 3552x1762 @ 1400k, got: %s", lowArgs)
	}

	// Fast LAN bitrate on 3552x1762 (6.26 MP @ 16 Mbps) must stay 1:1 native without scaling.
	fastLog := filepath.Join(t.TempDir(), "fast.log")
	fastShim := writeFakeFFmpeg(t, fmt.Sprintf("#!/bin/sh\necho \"$@\" >> %q\nsleep 5\n", fastLog))
	fastEnc, err := media.NewFFmpegEncoder(media.EncoderConfig{
		Codec:       media.CodecH264,
		Width:       3552,
		Height:      1762,
		FPS:         30,
		BitrateKbps: 16000,
		Quality:     media.QualityHigh,
		FFmpegBin:   fastShim,
		HWAccel:     media.HWAccelOff,
	})
	if err != nil {
		t.Fatalf("NewFFmpegEncoder(fast) error = %v", err)
	}
	fastArgs := waitFileNonEmpty(t, fastLog)
	_ = fastEnc.Close()
	if strings.Contains(fastArgs, "-vf scale=") || !strings.Contains(fastArgs, "-pix_fmt yuv444p") {
		t.Fatalf("expected native 4:4:4 without -vf scale= for 3552x1762 @ 16000k, got: %s", fastArgs)
	}
}

func waitFileNonEmpty(t *testing.T, path string) string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(path); err == nil && len(b) > 0 {
			return string(b)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", path)
	return ""
}
