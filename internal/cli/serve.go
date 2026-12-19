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
			Name:  "cdp-addr",
			Usage: "Local host:port exposed by the CDP proxy for AI agents",
			Value: serve.DefaultCDPProxyAddr,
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
			Name:  "ffmpeg-bin",
			Usage: "Path to ffmpeg executable (auto-detected from PATH or Playwright cache if empty)",
		},
		&cli.StringFlag{
			Name:  "initial-url",
			Usage: "Initial URL to open in User Space on startup",
		},
		&cli.StringFlag{
			Name:  "quic-listen",
			Usage: "Optional UDP bind address for Phase 2 QUIC fast-path",
			Value: "0.0.0.0",
		},
		&cli.IntFlag{
			Name:  "quic-port",
			Usage: "Optional fixed UDP port for Phase 2 QUIC fast-path (0 disables QUIC)",
			Value: serve.DefaultQUICPort,
		},
		&cli.StringFlag{
			Name:  "codec",
			Usage: "Video codec (h264 or vp8)",
			Value: string(media.CodecH264),
		},
	}
}

func runServe(c *cli.Context) error {
	return serve.RunDaemon(c.Context, serve.DaemonConfig{
		SocketPath:     c.String("socket"),
		CDPProxyAddr:   c.String("cdp-addr"),
		ExternalCDPURL: c.String("cdp-url"),
		UserDataDir:    c.String("user-data-dir"),
		ChromeBin:      c.String("chrome-bin"),
		FFmpegBin:      c.String("ffmpeg-bin"),
		InitialURL:     c.String("initial-url"),
		QUICListenAddr: c.String("quic-listen"),
		QUICPort:       c.Int("quic-port"),
		Codec:          media.Codec(c.String("codec")),
	})
}
