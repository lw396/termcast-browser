package cli

import (
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/serve"
	"github.com/urfave/cli/v2"
)

func serveCommand() *cli.Command {
	return &cli.Command{
		Name:   "serve",
		Usage:  "Run the remote Host Daemon managing the Personal Browser and CDP proxy",
		Flags:  serveFlags(),
		Action: runServe,
	}
}

func serveFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:  "socket",
			Usage: "Local Unix Domain Socket path for Viewer session IPC",
			Value: serve.DefaultSocketPath(),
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
			Value: serve.DefaultProfileDir(),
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
	}
}

func runServe(c *cli.Context) error {
	return serve.RunDaemon(c.Context, serve.DaemonConfig{
		SocketPath:     c.String("socket"),
		CDPProxyAddr:   c.String("cdp-addr"),
		QUICAddr:       c.String("quic-addr"),
		ExternalCDPURL: c.String("cdp-url"),
		UserDataDir:    c.String("user-data-dir"),
		ChromeBin:      c.String("chrome-bin"),
		InitialURL:     c.String("initial-url"),
		Codec:          media.Codec(c.String("codec")),
	})
}
