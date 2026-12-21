package cli

import (
	"cmp"
	"context"
	"io"
	"os"

	"github.com/lw396/termcast-browser/internal/paths"
	"github.com/lw396/termcast-browser/internal/serve"
	"github.com/lw396/termcast-browser/internal/setup"
	"github.com/urfave/cli/v2"
)

func connectCommand() *cli.Command {
	return &cli.Command{
		Name:  "connect",
		Usage: "Bridge SSH stdin/stdout to the local Host Daemon (autostarting it if needed)",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:  "socket",
				Usage: "Local Unix Domain Socket path of the Host Daemon",
				Value: paths.SocketPath(),
			},
			&cli.BoolFlag{
				Name:  "no-autostart",
				Usage: "Do not automatically start `termcast-browser serve` if it is not running",
			},
			&cli.BoolFlag{
				Name:  "no-auto-install",
				Usage: "Do not automatically download missing browser or ffmpeg dependencies",
			},
		},
		Action: runConnect,
	}
}

func runConnect(c *cli.Context) error {
	sockPath := c.String("socket")
	autoStart := !c.Bool("no-autostart")
	noAutoInstall := c.Bool("no-auto-install")
	progressOut := c.App.ErrWriter

	// If a Host Daemon socket already exists (e.g. started in local raw mode),
	// ensure remote ffmpeg is ready before dialing so downloads do not consume handshake timeout.
	if autoStart {
		if _, statErr := os.Stat(sockPath); statErr == nil {
			if _, err := setup.EnsureDependencies(c.Context, setup.EnsureOptions{
				NeedFFmpeg:    true,
				NoAutoInstall: noAutoInstall,
				Progress:      progressOut,
			}); err != nil {
				return err
			}
		}
	}

	stdin := cmp.Or[io.Reader](c.App.Reader, os.Stdin)
	stdout := cmp.Or[io.Writer](c.App.Writer, os.Stdout)
	var onDownEOF func()
	if stdout == os.Stdout {
		onDownEOF = func() { _ = os.Stdout.Close() }
	}

	return serve.RunConnect(c.Context, serve.ConnectConfig{
		SocketPath:    sockPath,
		AutoStart:     autoStart,
		NoAutoInstall: noAutoInstall,
		Stdin:         stdin,
		Stdout:        stdout,
		OnDownEOF:     onDownEOF,
		BeforeAutostart: func(ctx context.Context) error {
			_, err := setup.EnsureDependencies(ctx, setup.EnsureOptions{
				NeedBrowser:   true,
				NeedFFmpeg:    true,
				NoAutoInstall: noAutoInstall,
				Progress:      progressOut,
			})
			return err
		},
	})
}
