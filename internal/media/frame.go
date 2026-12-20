package media

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

type PixelFormat string

const (
	PixelFormatRGBA PixelFormat = "rgba"
)

type Codec string

const (
	CodecRaw     Codec = "raw"
	CodecH264    Codec = "h264"
	CodecVP8     Codec = "vp8"
	DefaultCodec Codec = CodecH264
)

var ErrAwaitingKeyFrame = errors.New("media: awaiting stream header keyframe")

type codecSpec struct {
	container   string
	streamMagic []byte
}

var codecOrder = []Codec{CodecH264, CodecVP8}

var ffmpegCodecs = map[Codec]codecSpec{
	CodecH264: {
		container:   "flv",
		streamMagic: []byte{'F', 'L', 'V', 0x01},
	},
	CodecVP8: {
		container:   "ivf",
		streamMagic: []byte{'D', 'K', 'I', 'F'},
	},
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

func packEvenRGBA(frame *Frame, targetW, targetH int) ([]byte, error) {
	if frame == nil {
		return nil, errors.New("media: frame is nil")
	}
	if frame.Format != PixelFormatRGBA {
		return nil, fmt.Errorf("media: unsupported pixel format %q (want rgba)", frame.Format)
	}
	if frame.Width < targetW || frame.Height < targetH {
		return nil, fmt.Errorf("media: frame %dx%d smaller than encoder %dx%d", frame.Width, frame.Height, targetW, targetH)
	}

	stride := cmp.Or(frame.Stride, frame.Width*4)
	if len(frame.Data) < stride*targetH {
		return nil, fmt.Errorf("media: frame buffer too short (%d bytes)", len(frame.Data))
	}
	if stride == targetW*4 && frame.Height == targetH {
		return frame.Data[:targetW*targetH*4], nil
	}

	rowBytes := targetW * 4
	out := make([]byte, rowBytes*targetH)
	for y := range targetH {
		srcStart := y * stride
		dstStart := y * rowBytes
		copy(out[dstStart:dstStart+rowBytes], frame.Data[srcStart:srcStart+rowBytes])
	}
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
	if dataHome := os.Getenv("XDG_DATA_HOME"); dataHome != "" {
		return []string{filepath.Join(dataHome, "termcast-browser", "ffmpeg")}
	}
	if home, err := os.UserHomeDir(); err == nil {
		return []string{filepath.Join(home, ".local", "share", "termcast-browser", "ffmpeg")}
	}
	return nil
}

func findFFmpegInManaged(dirs []string) string {
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		candidate := filepath.Join(dir, "ffmpeg")
		if isExecutable(candidate) {
			return candidate
		}
	}
	return ""
}

func findFFmpegInPath(pathEnv string) string {
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		candidate := filepath.Join(dir, "ffmpeg")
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
