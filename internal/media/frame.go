package media

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lw396/termcast-browser/internal/paths"
)

type PixelFormat string

const (
	PixelFormatRGBA PixelFormat = "rgba"
)

type Codec string

const (
	CodecRaw     Codec = "raw"
	CodecPNG     Codec = "png"
	CodecTile    Codec = "tile"
	CodecH264    Codec = "h264"
	CodecVP8     Codec = "vp8"
	DefaultCodec Codec = CodecH264
)

var (
	ErrAwaitingKeyFrame = errors.New("media: awaiting stream header keyframe")
	errEncoderClosed    = errors.New("media: encoder closed")
	errDecoderClosed    = errors.New("media: decoder closed")
)

type codecSpec struct {
	container       string
	streamMagic     []byte
	softwareEncoder string
	readPacket      func(r io.Reader, includeHeader bool) (codedFrame, error)
	extractHeader   func(data []byte) []byte
}

var codecOrder = []Codec{CodecH264, CodecVP8}

var ffmpegCodecs = map[Codec]codecSpec{
	CodecH264: {
		container:       "flv",
		streamMagic:     []byte{'F', 'L', 'V', 0x01},
		softwareEncoder: swEncoderH264,
		readPacket:      readFLVPacket,
		extractHeader:   extractFLVHeader,
	},
	CodecVP8: {
		container:       "ivf",
		streamMagic:     []byte{'D', 'K', 'I', 'F'},
		softwareEncoder: swEncoderVP8,
		readPacket:      readIVFPacket,
		extractHeader:   extractIVFHeader,
	},
}

func (c Codec) IsInterFrame() bool {
	_, ok := ffmpegCodecs[c]
	return ok
}

func DefaultCodecForMode(local bool) Codec {
	if local {
		return CodecRaw
	}
	return DefaultCodec
}

func ValidateCodec(codec Codec) error {
	if codec == "" || IsSupportedCodec(codec) {
		return nil
	}
	return fmt.Errorf("unsupported codec %q", codec)
}

func IsSupportedCodec(codec Codec) bool {
	if codec == CodecRaw {
		return true
	}
	_, ok := ffmpegCodecs[codec]
	return ok
}

func PreferredCodecs(primary Codec) []string {
	primary = cmp.Or(primary, DefaultCodec)
	out := make([]string, 0, len(codecOrder))
	if IsSupportedCodec(primary) {
		out = append(out, string(primary))
	}
	for _, c := range codecOrder {
		if c != primary {
			out = append(out, string(c))
		}
	}
	return out
}

func NegotiateCodec(requested []string, fallback Codec) Codec {
	for _, name := range requested {
		c := Codec(name)
		if IsSupportedCodec(c) {
			return c
		}
	}
	if IsSupportedCodec(fallback) {
		return fallback
	}
	return DefaultCodec
}

func lookupCodecSpec(codec Codec) (codecSpec, error) {
	spec, ok := ffmpegCodecs[codec]
	if !ok {
		return codecSpec{}, fmt.Errorf("media: unsupported codec %q", codec)
	}
	return spec, nil
}

type Frame struct {
	Width     int
	Height    int
	Stride    int
	Format    PixelFormat
	Data      []byte
	Timestamp time.Duration
}

type EncodedPacket struct {
	Codec     Codec
	Data      []byte
	Timestamp time.Duration
	KeyFrame  bool
}

type FFmpegSource string

const (
	FFmpegSourcePath       FFmpegSource = "path"
	FFmpegSourcePlaywright FFmpegSource = "playwright"
	FFmpegSourceManaged    FFmpegSource = "managed"
)

type FFmpegMatch struct {
	Path   string
	Source FFmpegSource
}

type FFmpegDiscoveryOptions struct {
	PathEnv        string
	PlaywrightDirs []string
	ManagedDirs    []string
}

func DiscoverFFmpeg() (string, error) {
	match, err := DiscoverFFmpegDetailed()
	return match.Path, err
}

func DiscoverFFmpegDetailed() (FFmpegMatch, error) {
	return DiscoverFFmpegDetailedIn(defaultFFmpegDiscoveryOptions())
}

func DiscoverFFmpegIn(opts FFmpegDiscoveryOptions) (string, error) {
	match, err := DiscoverFFmpegDetailedIn(opts)
	return match.Path, err
}

func DiscoverFFmpegDetailedIn(opts FFmpegDiscoveryOptions) (FFmpegMatch, error) {
	if pathBin := findFFmpegInPath(opts.PathEnv); pathBin != "" {
		return FFmpegMatch{Path: pathBin, Source: FFmpegSourcePath}, nil
	}
	if pwBin := findFFmpegInPlaywright(opts.PlaywrightDirs); pwBin != "" {
		return FFmpegMatch{Path: pwBin, Source: FFmpegSourcePlaywright}, nil
	}
	if managedBin := findFFmpegInManaged(opts.ManagedDirs); managedBin != "" {
		return FFmpegMatch{Path: managedBin, Source: FFmpegSourceManaged}, nil
	}
	return FFmpegMatch{}, errors.New("media: no ffmpeg binary found on PATH, in Playwright cache, or in user-space ffmpeg directory")
}

func resolveFFmpegBinary(override string) (string, error) {
	if override != "" {
		return override, nil
	}
	return DiscoverFFmpeg()
}

func normalizeEvenDims(width, height int) (int, int) {
	return max(width&^1, 2), max(height&^1, 2)
}

func validateRGBAFrame(frame *Frame, targetW, targetH int) (int, error) {
	if frame == nil {
		return 0, errors.New("media: nil frame")
	}
	if frame.Format != PixelFormatRGBA {
		return 0, fmt.Errorf("media: unsupported pixel format %q (want rgba)", frame.Format)
	}
	if frame.Width < targetW || frame.Height < targetH {
		return 0, fmt.Errorf("media: frame %dx%d smaller than encoder %dx%d", frame.Width, frame.Height, targetW, targetH)
	}
	rowBytes := targetW * 4
	stride := cmp.Or(frame.Stride, frame.Width*4)
	if stride < rowBytes {
		return 0, fmt.Errorf("media: invalid frame stride %d (min %d)", stride, rowBytes)
	}
	if len(frame.Data) < stride*targetH {
		return 0, fmt.Errorf("media: frame buffer too short (%d bytes)", len(frame.Data))
	}
	return stride, nil
}

func packEvenRGBA(frame *Frame, targetW, targetH int) ([]byte, error) {
	stride, err := validateRGBAFrame(frame, targetW, targetH)
	if err != nil {
		return nil, err
	}
	rowBytes := targetW * 4
	if stride == rowBytes && frame.Height == targetH {
		return frame.Data[:rowBytes*targetH], nil
	}
	out := make([]byte, rowBytes*targetH)
	copyPackedRGBA(out, frame.Data, packedRGBACopy{
		widthBytes: rowBytes,
		height:     targetH,
		stride:     stride,
	})
	return out, nil
}

func isStreamHeader(spec codecSpec, data []byte) bool {
	return bytes.HasPrefix(data, spec.streamMagic)
}

func defaultFFmpegDiscoveryOptions() FFmpegDiscoveryOptions {
	var pwDirs []string
	if envDir := os.Getenv("PLAYWRIGHT_BROWSERS_PATH"); envDir != "" && envDir != "0" {
		pwDirs = append(pwDirs, envDir)
	}
	if home, err := os.UserHomeDir(); err == nil {
		pwDirs = append(pwDirs,
			filepath.Join(home, ".cache", "ms-playwright"),
			filepath.Join(home, "Library", "Caches", "ms-playwright"),
		)
	}
	return FFmpegDiscoveryOptions{
		PathEnv:        os.Getenv("PATH"),
		PlaywrightDirs: pwDirs,
		ManagedDirs:    defaultManagedFFmpegDirs(),
	}
}

func defaultManagedFFmpegDirs() []string {
	return []string{paths.FFmpegDir()}
}

func findFFmpegInManaged(dirs []string) string {
	return findExecutableInDirs(dirs, "ffmpeg")
}

func findFFmpegInPath(pathEnv string) string {
	return findExecutableInDirs(filepath.SplitList(pathEnv), "ffmpeg")
}

func findExecutableInDirs(dirs []string, name string) string {
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		candidate := filepath.Join(dir, name)
		if isExecutable(candidate) {
			return candidate
		}
	}
	return ""
}

type pwFFmpegDir struct {
	rev  int
	path string
}

func findFFmpegInPlaywright(dirs []string) string {
	var matches []pwFFmpegDir
	for _, root := range dirs {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			suffix, ok := strings.CutPrefix(entry.Name(), "ffmpeg-")
			if !ok {
				continue
			}
			rev, err := strconv.Atoi(suffix)
			if err != nil {
				continue
			}
			matches = append(matches, pwFFmpegDir{rev: rev, path: filepath.Join(root, entry.Name())})
		}
	}

	slices.SortFunc(matches, func(a, b pwFFmpegDir) int {
		return cmp.Compare(b.rev, a.rev)
	})
	names := playwrightFFmpegCandidates(runtime.GOOS, runtime.GOARCH)
	for _, m := range matches {
		for _, name := range names {
			candidate := filepath.Join(m.path, name)
			if isExecutable(candidate) {
				return candidate
			}
		}
	}
	return ""
}

func playwrightFFmpegCandidates(goos, goarch string) []string {
	var preferred string
	switch goos {
	case "linux":
		if goarch == "arm64" {
			preferred = "ffmpeg-linux-arm64"
		} else {
			preferred = "ffmpeg-linux"
		}
	case "darwin":
		if goarch == "arm64" {
			preferred = "ffmpeg-mac-arm64"
		} else {
			preferred = "ffmpeg-mac"
		}
	}
	all := []string{"ffmpeg-linux", "ffmpeg-linux-arm64", "ffmpeg-mac", "ffmpeg-mac-arm64", "ffmpeg"}
	if preferred == "" {
		return all
	}
	out := make([]string, 0, len(all))
	out = append(out, preferred)
	for _, name := range all {
		if name != preferred {
			out = append(out, name)
		}
	}
	return out
}

func isExecutable(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return info.Mode()&0o111 != 0
}
