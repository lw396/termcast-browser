package media

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

type PixelFormat string

const (
	PixelFormatRGBA PixelFormat = "rgba"
	PixelFormatBGRA PixelFormat = "bgra"
	PixelFormatI420 PixelFormat = "i420"
)

type Codec string

const (
	CodecH264 Codec = "h264"
	CodecVP8  Codec = "vp8"
)

var (
	flvStreamMagic = []byte{'F', 'L', 'V', 0x01}
	ivfStreamMagic = []byte{'D', 'K', 'I', 'F'}
)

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

type FFmpegDiscoveryOptions struct {
	PathEnv        string
	PlaywrightDirs []string
}

func DiscoverFFmpeg() (string, error) {
	return DiscoverFFmpegIn(defaultFFmpegDiscoveryOptions())
}

func DiscoverFFmpegIn(opts FFmpegDiscoveryOptions) (string, error) {
	if pathBin := findFFmpegInPath(opts.PathEnv); pathBin != "" {
		return pathBin, nil
	}
	if pwBin := findFFmpegInPlaywright(opts.PlaywrightDirs); pwBin != "" {
		return pwBin, nil
	}
	return "", errors.New("media: no ffmpeg binary found on PATH or in Playwright cache")
}

func validateCodec(codec Codec) error {
	switch codec {
	case CodecH264, CodecVP8:
		return nil
	default:
		return fmt.Errorf("media: unsupported codec %q", codec)
	}
}

func resolveFFmpegBinary(override string) (string, error) {
	if override != "" {
		return override, nil
	}
	return DiscoverFFmpeg()
}

func normalizeEvenDims(width, height int) (int, int) {
	w := max(width&^1, 2)
	h := max(height&^1, 2)
	return w, h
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

func isStreamHeader(codec Codec, data []byte) bool {
	switch codec {
	case CodecH264:
		return bytes.HasPrefix(data, flvStreamMagic)
	case CodecVP8:
		return bytes.HasPrefix(data, ivfStreamMagic)
	default:
		return false
	}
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
	}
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
	names := []string{"ffmpeg-linux", "ffmpeg-linux-arm64", "ffmpeg-mac", "ffmpeg-mac-arm64", "ffmpeg"}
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

func isExecutable(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return info.Mode()&0o111 != 0
}
