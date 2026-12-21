package cli

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/paths"
	"github.com/lw396/termcast-browser/internal/serve"
	"github.com/lw396/termcast-browser/internal/setup"
	"github.com/urfave/cli/v2"
)

func serveCommand() *cli.Command {
	return &cli.Command{
		Name:   "serve",
		Usage:  "Run the Host Daemon managing the Personal Browser and CDP proxy",
		Flags:  serveFlags(),
		Action: runServe,
	}
}

func serveFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:  "socket",
			Usage: "Local Unix Domain Socket path for Viewer session IPC",
			Value: paths.SocketPath(),
		},
		&cli.StringFlag{
			Name:    "cdp-addr",
			Usage:   "Local host:port exposed by the CDP proxy for AI agents",
			Value:   serve.DefaultCDPProxyAddr,
			EnvVars: []string{"TERMCAST_CDP_ADDR"},
		},
		&cli.StringFlag{
			Name:    "quic-addr",
			Usage:   `UDP host:port for QUIC fast-path (default :9223 with automatic :0 fallback; "off" to disable)`,
			EnvVars: []string{"TERMCAST_QUIC_ADDR"},
		},
		&cli.StringFlag{
			Name:  "cdp-url",
			Usage: "Attach to an already running external Chrome CDP endpoint instead of launching one",
		},
		&cli.StringFlag{
			Name:  "user-data-dir",
			Usage: "Persistent Personal Browser --user-data-dir directory",
			Value: paths.ProfileDir(),
		},
		&cli.StringFlag{
			Name:  "chrome-bin",
			Usage: "Path to Chrome/Chromium executable (auto-detected if empty)",
		},
		&cli.StringFlag{
			Name:  "initial-url",
			Usage: "Initial URL to open in User Space on startup",
		},
		&cli.StringFlag{
			Name:  "codec",
			Usage: "Default video codec (h264, vp8, or raw)",
			Value: string(media.DefaultCodec),
		},
		&cli.StringFlag{
			Name:    "hwaccel",
			Usage:   "Hardware video encoder mode for remote streaming (auto or off)",
			Value:   string(media.HWAccelAuto),
			EnvVars: []string{"TERMCAST_HWACCEL"},
		},
		&cli.BoolFlag{
			Name:  "no-auto-install",
			Usage: "Do not automatically download missing browser dependency",
		},
	}
}

func runServe(c *cli.Context) error {
	codec := media.Codec(c.String("codec"))
	if err := media.ValidateCodec(codec); err != nil {
		return fmt.Errorf("serve: %w", err)
	}
	hwaccel, err := media.ParseHWAccelMode(c.String("hwaccel"))
	if err != nil {
		return err
	}

	chromeBin := c.String("chrome-bin")
	if c.String("cdp-url") == "" && chromeBin == "" {
		resolved, err := setup.EnsureBrowser(c.Context, setup.ChromeOptions{
			NoAutoInstall: c.Bool("no-auto-install"),
			Progress:      c.App.ErrWriter,
		})
		if err != nil {
			return err
		}
		chromeBin = resolved
	}

	err = serve.RunDaemon(c.Context, serve.DaemonConfig{
		SocketPath:     c.String("socket"),
		CDPProxyAddr:   c.String("cdp-addr"),
		QUICAddr:       c.String("quic-addr"),
		ExternalCDPURL: c.String("cdp-url"),
		UserDataDir:    c.String("user-data-dir"),
		ChromeBin:      chromeBin,
		HWAccel:        hwaccel,
		InitialURL:     c.String("initial-url"),
		Codec:          codec,
	})
	if err != nil && errors.Is(err, chrome.ErrLaunchFailed) && runtime.GOOS == "linux" && chromeBin != "" {
		diagCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if diag, diagErr := setup.DiagnoseBrowserLibs(diagCtx, chromeBin); diagErr == nil && len(diag.Missing) > 0 {
			return fmt.Errorf("%w (missing shared libraries: %s; install with: %s)",
				err, strings.Join(diag.Missing, ", "), diag.InstallHint)
		}
	}
	return err
}
