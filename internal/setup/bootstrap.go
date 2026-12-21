package setup

import (
	"context"
	"fmt"
	"io"
	"net/http"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
)

type EnsureOptions struct {
	NeedBrowser    bool
	NeedFFmpeg     bool
	NoAutoInstall  bool
	ChromeBaseURL  string
	FFmpegBaseURL  string
	BrowsersDir    string
	FFmpegDir      string
	GOOS           string
	GOARCH         string
	Progress       io.Writer
	Client         *http.Client
	ChromeDiscover *chrome.DiscoveryOptions
	FFmpegDiscover *media.FFmpegDiscoveryOptions
}

type EnsureResult struct {
	BrowserPath       string
	BrowserDownloaded bool
	FFmpegPath        string
	FFmpegDownloaded  bool
}

func EnsureDependencies(ctx context.Context, opts EnsureOptions) (EnsureResult, error) {
	chromeOpts := opts.chromeOptions()
	ffmpegOpts := opts.ffmpegOptions()

	var res EnsureResult
	missingBrowser, missingFFmpeg := false, false
	if opts.NeedBrowser {
		if match, err := DiscoverBrowser(chromeOpts); err == nil {
			res.BrowserPath = match.Path
		} else {
			missingBrowser = true
		}
	}
	if opts.NeedFFmpeg {
		if match, err := DiscoverFFmpeg(ffmpegOpts); err == nil {
			res.FFmpegPath = match.Path
		} else {
			missingFFmpeg = true
		}
	}

	totalSteps := boolCount(missingBrowser) + boolCount(missingFFmpeg)
	step := 0

	if missingBrowser {
		step++
		chromeOpts.Step = formatStep(step, totalSteps)
		chromeOpts.Force = true
		path, err := EnsureBrowser(ctx, chromeOpts)
		if err != nil {
			return res, err
		}
		res.BrowserPath = path
		res.BrowserDownloaded = true
	}

	if missingFFmpeg {
		step++
		ffmpegOpts.Step = formatStep(step, totalSteps)
		ffmpegOpts.Force = true
		path, err := EnsureFFmpeg(ctx, ffmpegOpts)
		if err != nil {
			return res, err
		}
		res.FFmpegPath = path
		res.FFmpegDownloaded = true
	}

	return res, nil
}

func (o EnsureOptions) chromeOptions() ChromeOptions {
	return ChromeOptions{
		BaseURL:       o.ChromeBaseURL,
		BrowsersDir:   o.BrowsersDir,
		GOOS:          o.GOOS,
		GOARCH:        o.GOARCH,
		NoAutoInstall: o.NoAutoInstall,
		Progress:      o.Progress,
		Client:        o.Client,
		DiscoverOpts:  o.ChromeDiscover,
	}
}

func (o EnsureOptions) ffmpegOptions() FFmpegOptions {
	return FFmpegOptions{
		BaseURL:       o.FFmpegBaseURL,
		FFmpegDir:     o.FFmpegDir,
		GOOS:          o.GOOS,
		GOARCH:        o.GOARCH,
		NoAutoInstall: o.NoAutoInstall,
		Progress:      o.Progress,
		Client:        o.Client,
		DiscoverOpts:  o.FFmpegDiscover,
	}
}

func boolCount(b bool) int {
	if b {
		return 1
	}
	return 0
}

func formatStep(step, total int) string {
	if total <= 0 {
		return ""
	}
	return fmt.Sprintf("%d/%d", step, total)
}
