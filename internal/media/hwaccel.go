package media

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

type HWAccelMode string

const (
	HWAccelAuto HWAccelMode = "auto"
	HWAccelOff  HWAccelMode = "off"
)

const (
	hwEncoderVideoToolbox = "h264_videotoolbox"
	hwEncoderNVENC        = "h264_nvenc"
	hwEncoderVAAPI        = "h264_vaapi"
	swEncoderH264         = "libx264"
	swEncoderVP8          = "libvpx"

	defaultHWProbeTimeout = 3 * time.Second
	defaultVAAPIDevice    = "/dev/dri/renderD128"
	probeFrameWidth       = 160
	probeFrameHeight      = 128
	probeFrameFPS         = 30
	probeBitrateKbps      = 1000
)

func ParseHWAccelMode(raw string) (HWAccelMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(HWAccelAuto):
		return HWAccelAuto, nil
	case string(HWAccelOff):
		return HWAccelOff, nil
	default:
		return "", fmt.Errorf("media: invalid hwaccel mode %q (want auto or off)", raw)
	}
}

type HWProbeOptions struct {
	FFmpegBin   string
	Codec       Codec
	GOOS        string
	VAAPIDevice string
	Timeout     time.Duration
	ProbeAll    bool
}

type HWProbeCandidate struct {
	Encoder   string
	Available bool
	Error     string
}

type HWProbeResult struct {
	Codec       Codec
	Selected    string
	VAAPIDevice string
	Candidates  []HWProbeCandidate
}

func (r HWProbeResult) SoftwareEncoder() string {
	return softwareEncoderForCodec(cmp.Or(r.Codec, DefaultCodec))
}

func softwareEncoderForCodec(codec Codec) string {
	if codec == CodecVP8 {
		return swEncoderVP8
	}
	return swEncoderH264
}

func hardwareCandidates(goos string, codec Codec) []string {
	if codec != CodecH264 {
		return nil
	}
	switch goos {
	case "darwin":
		return []string{hwEncoderVideoToolbox}
	case "linux":
		return []string{hwEncoderNVENC, hwEncoderVAAPI}
	default:
		return nil
	}
}

func ProbeHardwareEncoder(ctx context.Context, opts HWProbeOptions) HWProbeResult {
	codec := cmp.Or(opts.Codec, DefaultCodec)
	goos := cmp.Or(opts.GOOS, runtime.GOOS)
	result := HWProbeResult{Codec: codec}

	candidates := hardwareCandidates(goos, codec)
	if len(candidates) == 0 {
		return result
	}

	bin, err := resolveFFmpegBinary(opts.FFmpegBin)
	if err != nil {
		return result
	}

	vaapiDev := cmp.Or(opts.VAAPIDevice, detectVAAPIDevice())
	timeout := cmp.Or(opts.Timeout, defaultHWProbeTimeout)
	for _, encoder := range candidates {
		probeErr := trialEncodeSingleFrame(ctx, trialEncodeSpec{
			bin:         bin,
			encoder:     encoder,
			vaapiDevice: vaapiDev,
			timeout:     timeout,
		})
		cand := HWProbeCandidate{
			Encoder:   encoder,
			Available: probeErr == nil,
		}
		if probeErr != nil {
			cand.Error = probeErr.Error()
		}
		result.Candidates = append(result.Candidates, cand)

		if probeErr == nil && result.Selected == "" {
			result.Selected = encoder
			if encoder == hwEncoderVAAPI {
				result.VAAPIDevice = vaapiDev
			}
			if !opts.ProbeAll {
				return result
			}
		}
	}
	return result
}

type trialEncodeSpec struct {
	bin         string
	encoder     string
	vaapiDevice string
	timeout     time.Duration
}

type videoArgsSpec struct {
	codec       Codec
	encoder     string
	vaapiDevice string
	width       int
	height      int
	fps         int
	bitrateKbps int
	container   string
	maxFrames   int
}

func trialEncodeSingleFrame(ctx context.Context, spec trialEncodeSpec) error {
	probeCtx, cancel := context.WithTimeout(ctx, spec.timeout)
	defer cancel()

	args := buildVideoEncoderArgs(videoArgsSpec{
		codec:       CodecH264,
		encoder:     spec.encoder,
		vaapiDevice: spec.vaapiDevice,
		width:       probeFrameWidth,
		height:      probeFrameHeight,
		fps:         probeFrameFPS,
		bitrateKbps: probeBitrateKbps,
		container:   "flv",
		maxFrames:   1,
	})

	cmd := exec.CommandContext(probeCtx, spec.bin, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr := &limitedBuffer{}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return err
	}

	frameBytes := makeProbeRGBAFrame(probeFrameWidth, probeFrameHeight)
	writeDone := make(chan error, 1)
	go func() {
		_, wErr := stdin.Write(frameBytes)
		_ = stdin.Close()
		writeDone <- wErr
	}()

	coded, readErr := readFLVPacket(bufio.NewReaderSize(stdout, 32*1024), true)
	waitErr := cmd.Wait()
	writeErr := <-writeDone

	if readErr != nil || waitErr != nil || !coded.keyFrame || len(coded.data) == 0 {
		detail := cmp.Or(stderr.String(), errString(waitErr), errString(readErr), errString(writeErr), "empty output")
		return errors.New(detail)
	}
	return nil
}

func buildVideoEncoderArgs(spec videoArgsSpec) []string {
	args := []string{
		"-hide_banner",
		"-loglevel", "error",
	}
	if spec.encoder == hwEncoderVAAPI {
		args = append(args, "-vaapi_device", cmp.Or(spec.vaapiDevice, defaultVAAPIDevice))
	}
	args = append(args,
		"-f", "rawvideo",
		"-pix_fmt", "rgba",
		"-s", fmt.Sprintf("%dx%d", spec.width, spec.height),
		"-r", strconv.Itoa(spec.fps),
		"-i", "pipe:0",
	)
	if spec.maxFrames > 0 {
		args = append(args, "-frames:v", strconv.Itoa(spec.maxFrames))
	}

	bitrate := fmt.Sprintf("%dk", spec.bitrateKbps)
	args = append(args, buildCodecSpecificArgs(spec, bitrate)...)
	return append(args, "-flush_packets", "1", "-f", spec.container, "pipe:1")
}

func buildCodecSpecificArgs(spec videoArgsSpec, bitrate string) []string {
	gop := strconv.Itoa(spec.fps)
	switch spec.encoder {
	case hwEncoderVideoToolbox:
		return []string{
			"-c:v", hwEncoderVideoToolbox,
			"-realtime", "1",
			"-pix_fmt", "yuv420p",
			"-b:v", bitrate,
			"-maxrate", bitrate,
			"-bufsize", bitrate,
			"-bf", "0",
			"-g", gop,
		}
	case hwEncoderNVENC:
		return []string{
			"-c:v", hwEncoderNVENC,
			"-preset", "p1",
			"-tune", "ll",
			"-pix_fmt", "yuv420p",
			"-b:v", bitrate,
			"-maxrate", bitrate,
			"-bufsize", bitrate,
			"-bf", "0",
			"-g", gop,
		}
	case hwEncoderVAAPI:
		return []string{
			"-vf", "format=nv12,hwupload",
			"-c:v", hwEncoderVAAPI,
			"-b:v", bitrate,
			"-maxrate", bitrate,
			"-bufsize", bitrate,
			"-bf", "0",
			"-g", gop,
		}
	case swEncoderVP8:
		return []string{
			"-c:v", swEncoderVP8,
			"-deadline", "realtime",
			"-cpu-used", "8",
			"-lag-in-frames", "0",
			"-error-resilient", "1",
			"-pix_fmt", "yuv420p",
			"-b:v", bitrate,
			"-g", gop,
		}
	default:
		return []string{
			"-c:v", swEncoderH264,
			"-preset", "ultrafast",
			"-tune", "zerolatency",
			"-pix_fmt", "yuv420p",
			"-b:v", bitrate,
			"-maxrate", bitrate,
			"-bufsize", bitrate,
			"-bf", "0",
			"-g", gop,
		}
	}
}

func detectVAAPIDevice() string {
	entries, err := os.ReadDir("/dev/dri")
	if err != nil {
		return defaultVAAPIDevice
	}
	var nodes []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "renderD") {
			nodes = append(nodes, filepath.Join("/dev/dri", entry.Name()))
		}
	}
	slices.Sort(nodes)
	if len(nodes) > 0 {
		return nodes[0]
	}
	return defaultVAAPIDevice
}

func makeProbeRGBAFrame(width, height int) []byte {
	buf := make([]byte, width*height*4)
	for i := 0; i < len(buf); i += 4 {
		buf[i] = 64
		buf[i+1] = 128
		buf[i+2] = 192
		buf[i+3] = 255
	}
	return buf
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
