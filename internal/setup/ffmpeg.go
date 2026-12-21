package setup

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/paths"
)

const (
	EnvFFmpegBaseURL     = "TERMCAST_FFMPEG_BASE_URL"
	DefaultFFmpegBaseURL = "https://github.com/shaka-project/static-ffmpeg-binaries/releases/download/n8.1.2-1"
)

func FFmpegBaseURL() string {
	if raw := strings.TrimSpace(os.Getenv(EnvFFmpegBaseURL)); raw != "" {
		return strings.TrimRight(raw, "/")
	}
	return DefaultFFmpegBaseURL
}

func FFmpegAssetName(goos, goarch string) (string, error) {
	switch goos + "/" + goarch {
	case "linux/amd64":
		return "ffmpeg-linux-x64", nil
	case "linux/arm64":
		return "ffmpeg-linux-arm64", nil
	case "darwin/amd64":
		return "ffmpeg-osx-x64", nil
	case "darwin/arm64":
		return "ffmpeg-osx-arm64", nil
	default:
		return "", fmt.Errorf("setup: unsupported static ffmpeg platform %s/%s", goos, goarch)
	}
}

var defaultFFmpegChecksums = map[string]string{
	"ffmpeg-linux-x64":   "9eac5b2b5076db5ff853a6fa0dcd6b8de7d0cac8481eadda6c47cd935825f1ee",
	"ffmpeg-linux-arm64": "6e7b1d7d1aa8c35e3fedd78a140aa0968717aeb7386ecfb0ee00773d9f0a4503",
	"ffmpeg-osx-x64":     "62c87854d851f202fc4a29bdda0fe7b6ebcddd37b863482ce1bdc81151b03fe4",
	"ffmpeg-osx-arm64":   "e7b9fcd97f95f333512d6e8b8ac24d9dbc08f189f36047695499bd7b57214b22",
}

type FFmpegOptions struct {
	BaseURL        string
	FFmpegDir      string
	GOOS           string
	GOARCH         string
	ExpectedSHA256 string
	NoAutoInstall  bool
	Force          bool
	Step           string
	Progress       io.Writer
	Client         *http.Client
	DiscoverOpts   *media.FFmpegDiscoveryOptions
}

func DiscoverFFmpeg(opts FFmpegOptions) (media.FFmpegMatch, error) {
	if opts.DiscoverOpts != nil {
		return media.DiscoverFFmpegDetailedIn(*opts.DiscoverOpts)
	}
	return media.DiscoverFFmpegDetailed()
}

func EnsureFFmpeg(ctx context.Context, opts FFmpegOptions) (string, error) {
	if !opts.Force {
		if match, err := DiscoverFFmpeg(opts); err == nil {
			return match.Path, nil
		}
	}
	if opts.NoAutoInstall {
		return "", fmt.Errorf("%w: no ffmpeg binary found (install ffmpeg on PATH or run `termcast-browser setup --ffmpeg`)", ErrAutoInstallDisabled)
	}

	assetName, err := FFmpegAssetName(cmp.Or(opts.GOOS, runtime.GOOS), cmp.Or(opts.GOARCH, runtime.GOARCH))
	if err != nil {
		return "", err
	}

	baseURL := cmp.Or(strings.TrimRight(opts.BaseURL, "/"), FFmpegBaseURL())
	expectedSHA, err := resolveFFmpegSHA256(ctx, opts, baseURL, assetName)
	if err != nil {
		return "", err
	}

	ffmpegDir := cmp.Or(opts.FFmpegDir, paths.FFmpegDir())
	destPath := filepath.Join(ffmpegDir, "ffmpeg")
	_, err = DownloadFile(ctx, DownloadRequest{
		URL:            baseURL + "/" + assetName,
		DestPath:       destPath,
		ExpectedSHA256: expectedSHA,
		Mode:           0o755,
		Step:           opts.Step,
		Component:      "static ffmpeg",
		Progress:       opts.Progress,
		Client:         opts.Client,
	})
	if err != nil {
		return "", err
	}
	return destPath, nil
}

func resolveFFmpegSHA256(ctx context.Context, opts FFmpegOptions, baseURL, assetName string) (string, error) {
	if sum := strings.TrimSpace(opts.ExpectedSHA256); sum != "" {
		return sum, nil
	}
	sum, err := fetchRemoteChecksum(ctx, opts.Client, baseURL+"/checksums.txt", assetName)
	if err != nil {
		return "", err
	}
	if sum != "" {
		return sum, nil
	}
	sum, err = fetchRemoteChecksum(ctx, opts.Client, baseURL+"/"+assetName+".sha256", assetName)
	if err != nil {
		return "", err
	}
	if sum != "" {
		return sum, nil
	}
	if baseURL == DefaultFFmpegBaseURL {
		if pinned, ok := defaultFFmpegChecksums[assetName]; ok {
			return pinned, nil
		}
	}
	return "", fmt.Errorf("setup: no SHA256 checksum available for %s at %s", assetName, baseURL)
}

func fetchRemoteChecksum(ctx context.Context, client *http.Client, url, assetName string) (string, error) {
	res, err := httpGetOptional(ctx, client, url, maxChecksumBytes)
	if err != nil {
		return "", fmt.Errorf("setup: fetch checksum %s: %w", url, err)
	}
	if res.status == http.StatusNotFound {
		return "", nil
	}
	if res.status != http.StatusOK {
		return "", fmt.Errorf("setup: fetch checksum %s returned HTTP %d", url, res.status)
	}
	sum, ok := ParseChecksumFile(string(res.body), assetName)
	if !ok {
		return "", fmt.Errorf("setup: checksum file %s does not list %s", url, assetName)
	}
	return sum, nil
}
