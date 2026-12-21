package media

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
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
	spec, err := lookupCodecSpec(cmp.Or(r.Codec, DefaultCodec))
	if err != nil {
		return swEncoderH264
	}
	return spec.softwareEncoder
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
	encoder          string
	vaapiDevice      string
	width            int
	height           int
	fps              int
	bitrateKbps      int
	crf              int
	vbvBufMultiplier float64
	prefer420        bool
	container        string
	maxFrames        int
}

func trialEncodeSingleFrame(ctx context.Context, spec trialEncodeSpec) error {
	probeCtx, cancel := context.WithTimeout(ctx, spec.timeout)
	defer cancel()

	codecInfo := ffmpegCodecs[CodecH264]
	args := buildVideoEncoderArgs(videoArgsSpec{
		encoder:     spec.encoder,
		vaapiDevice: spec.vaapiDevice,
		width:       probeFrameWidth,
		height:      probeFrameHeight,
		fps:         probeFrameFPS,
		bitrateKbps: probeBitrateKbps,
		container:   codecInfo.container,
		maxFrames:   1,
	})

	proc, err := startFFmpegProcCtx(probeCtx, "hwprobe", spec.bin, args)
	if err != nil {
		return err
	}

	frameBytes := makeProbeRGBAFrame(probeFrameWidth, probeFrameHeight)
	writeDone := make(chan error, 1)
	go func() {
		_, wErr := proc.stdin.Write(frameBytes)
		_ = proc.stdin.Close()
		writeDone <- wErr
	}()

	coded, readErr := codecInfo.readPacket(proc.stdout, true)
	waitErr := proc.cmd.Wait()
	writeErr := <-writeDone

	if readErr != nil || waitErr != nil || !coded.keyFrame || len(coded.data) == 0 {
		detail := cmp.Or(proc.stderr.String(), errString(waitErr), errString(readErr), errString(writeErr), "empty output")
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
	inFPS := softwareH264InputFPS(spec)
	args = append(args,
		"-f", "rawvideo",
		"-pix_fmt", "rgba",
		"-s", fmt.Sprintf("%dx%d", spec.width, spec.height),
		"-r", strconv.Itoa(inFPS),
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
	hwBuf := bitrate
	if spec.vbvBufMultiplier > 1.0 {
		hwBuf = fmt.Sprintf("%dk", int(math.Round(float64(spec.bitrateKbps)*spec.vbvBufMultiplier)))
	}
	h264RateArgs := []string{"-b:v", bitrate, "-maxrate", bitrate, "-bufsize", hwBuf, "-bf", "0", "-g", gop}

	switch spec.encoder {
	case hwEncoderVideoToolbox:
		return slices.Concat([]string{"-c:v", hwEncoderVideoToolbox, "-realtime", "1", "-pix_fmt", "yuv420p"}, h264RateArgs)
	case hwEncoderNVENC:
		return slices.Concat([]string{"-c:v", hwEncoderNVENC, "-preset", "p1", "-tune", "ll", "-pix_fmt", "yuv420p"}, h264RateArgs)
	case hwEncoderVAAPI:
		return slices.Concat([]string{"-vf", "format=nv12,hwupload", "-c:v", hwEncoderVAAPI}, h264RateArgs)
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
		// Software H.264 uses superfast (deblocking + CABAC), VBV-constrained CRF, and a 4s GOP
		// (PLI handles loss recovery). Upper tiers use full-chroma 4:4:4; lower tiers use 4:2:0
		// and automatically scale down ultra-HiDPI frames when bits-per-megapixel would otherwise
		// cause x264 VBV underflow (solid-gray macroblock bands).
		swGOP := strconv.Itoa(max(spec.fps*4, 30))
		bufMult := spec.vbvBufMultiplier
		if bufMult <= 0 {
			bufMult = 2.0
		}
		bufsize := fmt.Sprintf("%dk", max(int(math.Round(float64(spec.bitrateKbps)*bufMult)), 300))
		crf := strconv.Itoa(cmp.Or(spec.crf, softwareH264CRF(spec.bitrateKbps)))
		pixFmt := "yuv444p"
		if spec.prefer420 {
			pixFmt = "yuv420p"
		}
		var out []string
		if vf := softwareH264ScaleFilter(spec); vf != "" {
			out = append(out, "-vf", vf)
		}
		return append(out,
			"-c:v", swEncoderH264,
			"-preset", "superfast",
			"-tune", "zerolatency",
			"-pix_fmt", pixFmt,
			"-crf", crf,
			"-maxrate", bitrate,
			"-bufsize", bufsize,
			"-bf", "0",
			"-g", swGOP,
		)
	}
}

func softwareH264InputFPS(spec videoArgsSpec) int {
	if spec.encoder == swEncoderH264 && spec.width*spec.height > 2_500_000 && spec.bitrateKbps > 0 && spec.bitrateKbps < 8000 {
		return min(spec.fps, 20)
	}
	return spec.fps
}

func softwareH264ScaleFilter(spec videoArgsSpec) string {
	pixels := spec.width * spec.height
	if pixels <= 1_500_000 || spec.bitrateKbps <= 0 {
		return ""
	}
	kbpsPerMP := float64(spec.bitrateKbps) / (float64(pixels) / 1e6)
	if kbpsPerMP >= 750.0 {
		return ""
	}
	scale := min(max(math.Sqrt(kbpsPerMP/900.0), 0.5), 1.0)
	outW := max(2, int(math.Round(float64(spec.width)*scale))&^1)
	outH := max(2, int(math.Round(float64(spec.height)*scale))&^1)
	if outW >= spec.width && outH >= spec.height {
		return ""
	}
	return fmt.Sprintf("scale=%d:%d:flags=fast_bilinear", outW, outH)
}

func softwareH264CRF(bitrateKbps int) int {
	switch {
	case bitrateKbps >= 3500:
		return 18
	case bitrateKbps >= 1500:
		return 22
	default:
		return 26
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
