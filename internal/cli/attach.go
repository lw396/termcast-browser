package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"

	"github.com/lw396/termcast-browser/internal/attach"
	"github.com/lw396/termcast-browser/internal/config"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/paths"
	"github.com/lw396/termcast-browser/internal/serve"
	"github.com/lw396/termcast-browser/internal/setup"
	"github.com/lw396/termcast-browser/internal/ssh"
	"github.com/lw396/termcast-browser/internal/term"
	"github.com/lw396/termcast-browser/internal/version"
	"github.com/urfave/cli/v2"
)

func attachCommand() *cli.Command {
	return &cli.Command{
		Name:      "attach",
		Usage:     "Open the Personal Browser in this terminal (local by default, or over SSH when <ssh-host> is given)",
		ArgsUsage: "[ssh-host]",
		Flags:     attachFlags(),
		Action:    runAttach,
	}
}

func localAttachFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:  "socket",
			Usage: "Override Unix Domain Socket path of the Host Daemon",
		},
		&cli.StringFlag{
			Name:  "codec",
			Usage: "Preferred video codec (default: raw locally, h264 over SSH; options: raw, h264, vp8)",
		},
		&cli.StringFlag{
			Name:  "quality",
			Usage: "Video quality preset for remote streams (auto, low, balanced, high)",
		},
		&cli.StringFlag{
			Name:  "dpr",
			Usage: "Device pixel ratio for HiDPI rendering (auto or a positive number like 2)",
			Value: "auto",
		},
		&cli.StringFlag{
			Name:    "config",
			Usage:   "Path to Viewer configuration JSON file",
			EnvVars: []string{config.EnvConfigPath},
		},
		&cli.BoolFlag{
			Name:  "no-auto-install",
			Usage: "Do not automatically download missing remote binary, browser, or ffmpeg dependencies",
		},
	}
}

func attachFlags() []cli.Flag {
	flags := []cli.Flag{
		&cli.StringFlag{
			Name:  "ssh-bin",
			Usage: "SSH executable used to connect to the remote host",
			Value: ssh.DefaultSSHBin,
		},
		&cli.StringFlag{
			Name:  "remote-bin",
			Usage: "Path to termcast-browser binary on the remote host",
			Value: ssh.DefaultRemoteBin,
		},
		&cli.BoolFlag{
			Name:  "auto-upgrade",
			Usage: "Automatically replace a mismatched on-disk remote binary without prompting (never restarts a running Host Daemon)",
		},
		&cli.StringFlag{
			Name:  "remote-version",
			Usage: "Explicit release tag to install or sync on the remote host (required for dev builds when remote binary is missing)",
		},
	}
	return append(flags, localAttachFlags()...)
}

func runDefaultAttach(c *cli.Context) error {
	if c.Args().Present() {
		arg := c.Args().First()
		return fmt.Errorf("unknown command %q (use `termcast-browser attach %s` for remote SSH)", arg, arg)
	}
	return runLocalAttach(c)
}

func runAttach(c *cli.Context) error {
	if c.NArg() > 1 {
		return fmt.Errorf("too many arguments: expected at most one <ssh-host>")
	}
	host := c.Args().First()
	if host == "" {
		return runLocalAttach(c)
	}
	prefs, err := resolveAttachPrefs(c)
	if err != nil {
		return err
	}

	noAutoInstall := c.Bool("no-auto-install")
	progressOut := c.App.ErrWriter
	syncRes, err := ssh.SyncRemoteBinary(c.Context, ssh.SyncConfig{
		Host:          host,
		SSHBin:        c.String("ssh-bin"),
		RemoteBin:     c.String("remote-bin"),
		LocalVersion:  version.Current().Version,
		RemoteVersion: c.String("remote-version"),
		AutoUpgrade:   c.Bool("auto-upgrade"),
		NoAutoInstall: noAutoInstall,
		PromptIn:      c.App.Reader,
		Progress:      progressOut,
	})
	if err != nil {
		if c.Err() != nil {
			return nil
		}
		return err
	}

	return attach.Run(c.Context, attach.Config{
		Host:             host,
		SSHBin:           c.String("ssh-bin"),
		RemoteBin:        cmp.Or(syncRes.RemoteBin, c.String("remote-bin")),
		SocketPath:       c.String("socket"),
		ConfigPath:       prefs.configPath,
		Preferences:      prefs.preferences,
		SavedPreferences: prefs.savedPreferences,
		Codec:            prefs.codec,
		DPR:              prefs.dpr,
		GraphicsMode:     prefs.graphicsMode,
		Quality:          prefs.quality,
		DisableQUIC:      prefs.disableQUIC,
		NoAutoInstall:    noAutoInstall,
		Stdin:            c.App.Reader,
		Stdout:           c.App.Writer,
		LiveStderr:       progressOut,
		BeforeConnect:    remoteBeforeConnect(prefs.codec, noAutoInstall, progressOut),
	})
}

type resolvedAttachPrefs struct {
	configPath       string
	savedPreferences config.ViewerConfig
	preferences      config.ViewerConfig
	dpr              float64
	codec            media.Codec
	graphicsMode     term.GraphicsMode
	disableQUIC      bool
	quality          string
}

func resolveAttachPrefs(c *cli.Context) (resolvedAttachPrefs, error) {
	configPath := config.ResolvePath(c.String("config"))
	loaded, warnings := config.Load(configPath)
	for _, w := range warnings {
		_, _ = fmt.Fprintf(c.App.ErrWriter, "warning: config %s: %s\n", configPath, w)
	}

	merged, err := loaded.MergeCLI(config.CLIOverrides{
		DPRSet:     c.IsSet("dpr"),
		DPR:        c.String("dpr"),
		CodecSet:   c.IsSet("codec"),
		Codec:      c.String("codec"),
		QualitySet: c.IsSet("quality"),
		Quality:    c.String("quality"),
	})
	if err != nil {
		return resolvedAttachPrefs{}, fmt.Errorf("attach: %w", err)
	}
	dpr, err := merged.ParseDPR()
	if err != nil {
		return resolvedAttachPrefs{}, err
	}

	return resolvedAttachPrefs{
		configPath:       configPath,
		savedPreferences: loaded,
		preferences:      merged,
		dpr:              dpr,
		codec:            merged.EffectiveCodec(),
		graphicsMode:     merged.EffectiveGraphicsMode(),
		disableQUIC:      !merged.QUIC,
		quality:          merged.Quality,
	}, nil
}

func remoteBeforeConnect(codec media.Codec, noAutoInstall bool, progressOut io.Writer) func(context.Context) error {
	effective := cmp.Or(codec, media.DefaultCodecForMode(false))
	if !effective.IsInterFrame() {
		return nil
	}
	return func(ctx context.Context) error {
		_, err := setup.EnsureDependencies(ctx, setup.EnsureOptions{
			NeedFFmpeg:    true,
			NoAutoInstall: noAutoInstall,
			Progress:      progressOut,
		})
		return err
	}
}

func runLocalAttach(c *cli.Context) error {
	prefs, err := resolveAttachPrefs(c)
	if err != nil {
		return err
	}
	socketPath := cmp.Or(c.String("socket"), paths.SocketPath())
	noAutoInstall := c.Bool("no-auto-install")
	progressOut := c.App.ErrWriter
	needFFmpeg := cmp.Or(prefs.codec, media.DefaultCodecForMode(true)).IsInterFrame()

	return attach.Run(c.Context, attach.Config{
		SocketPath:       socketPath,
		ConfigPath:       prefs.configPath,
		Preferences:      prefs.preferences,
		SavedPreferences: prefs.savedPreferences,
		Codec:            prefs.codec,
		DPR:              prefs.dpr,
		GraphicsMode:     prefs.graphicsMode,
		Quality:          prefs.quality,
		DisableQUIC:      prefs.disableQUIC,
		Stdin:            c.App.Reader,
		Stdout:           c.App.Writer,
		DialLocal: func(ctx context.Context) (io.ReadWriteCloser, error) {
			return serve.DialOrStartDaemon(ctx, serve.ConnectConfig{
				SocketPath:    socketPath,
				AutoStart:     true,
				NoAutoInstall: noAutoInstall,
				BeforeAutostart: func(ctx context.Context) error {
					_, err := setup.EnsureDependencies(ctx, setup.EnsureOptions{
						NeedBrowser:   true,
						NeedFFmpeg:    needFFmpeg,
						NoAutoInstall: noAutoInstall,
						Progress:      progressOut,
					})
					return err
				},
			})
		},
	})
}
