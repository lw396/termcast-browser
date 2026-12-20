package cli

import (
	"fmt"
	"io"

	"github.com/lw396/termcast-browser/internal/setup"
	"github.com/urfave/cli/v2"
)

func setupCommand() *cli.Command {
	return &cli.Command{
		Name:   "setup",
		Usage:  "Check and install missing user-space dependencies (browser, ffmpeg)",
		Flags:  setupFlags(),
		Action: runSetup,
	}
}

func setupFlags() []cli.Flag {
	return []cli.Flag{
		&cli.BoolFlag{
			Name:  "browser",
			Usage: "Check and install Chrome for Testing in user space if missing",
		},
		&cli.BoolFlag{
			Name:  "ffmpeg",
			Usage: "Check and install static ffmpeg in user space if missing",
		},
		&cli.BoolFlag{
			Name:  "no-auto-install",
			Usage: "Verify dependencies without downloading anything",
		},
	}
}

type setupSelection struct {
	browser bool
	ffmpeg  bool
}

func runSetup(c *cli.Context) error {
	sel := setupSelection{
		browser: c.Bool("browser"),
		ffmpeg:  c.Bool("ffmpeg"),
	}
	if !sel.browser && !sel.ffmpeg {
		sel.browser = true
		sel.ffmpeg = true
	}

	res, err := setup.EnsureDependencies(c.Context, setup.EnsureOptions{
		NeedBrowser:   sel.browser,
		NeedFFmpeg:    sel.ffmpeg,
		NoAutoInstall: c.Bool("no-auto-install"),
		Progress:      c.App.ErrWriter,
	})
	if err != nil {
		return err
	}

	printSetupSummary(c.App.Writer, res, sel)
	return nil
}

func printSetupSummary(w io.Writer, res setup.EnsureResult, sel setupSelection) {
	if sel.browser {
		status := "ready"
		if res.BrowserDownloaded {
			status = "installed"
		}
		_, _ = fmt.Fprintf(w, "Browser: %s (%s)\n", res.BrowserPath, status)
	}
	if sel.ffmpeg {
		status := "ready"
		if res.FFmpegDownloaded {
			status = "installed"
		}
		_, _ = fmt.Fprintf(w, "FFmpeg: %s (%s)\n", res.FFmpegPath, status)
	}
}
