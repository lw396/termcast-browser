package cli

import (
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/serve"
	"github.com/urfave/cli/v2"
)

func serveCommand() *cli.Command {
	return &cli.Command{
		Name:   "serve",
		Usage:  "Run the remote daemon managing headless Chrome and WebRTC streaming",
		Flags:  serveFlags(),
		Action: runServe,
	}
}

func serveFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:  "socket",
			Usage: "Local Unix Domain Socket path for handshake IPC",
			Value: serve.DefaultSocketPath(),
		},
		&cli.StringFlag{
			Name:  "listen",
			Usage: "UDP bind address for WebRTC ICEUDPMux",
			Value: "0.0.0.0",
		},
		&cli.IntFlag{
			Name:  "udp-port",
			Usage: "Fixed UDP port for WebRTC ICEUDPMux",
			Value: serve.DefaultUDPPort,
		},
		&cli.StringFlag{
			Name:  "cdp-addr",
			Usage: "Local host:port exposed by headless Chrome for CDP",
			Value: serve.DefaultCDPAddr,
		},
		&cli.StringFlag{
			Name:  "user-data-dir",
			Usage: "Persistent Chrome --user-data-dir directory",
		},
		&cli.StringFlag{
			Name:  "chrome-bin",
			Usage: "Path to Chrome/Chromium executable (auto-detected if empty)",
		},
		&cli.StringSliceFlag{
			Name:  "nat-ip",
			Usage: "Optional advertised NAT 1:1 / Tailscale IP(s) for ICE candidates",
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
		SocketPath:  c.String("socket"),
		ListenAddr:  c.String("listen"),
		UDPPort:     c.Int("udp-port"),
		CDPAddr:     c.String("cdp-addr"),
		UserDataDir: c.String("user-data-dir"),
		ChromeBin:   c.String("chrome-bin"),
		NAT1To1IPs:  c.StringSlice("nat-ip"),
		Codec:       media.Codec(c.String("codec")),
	})
}
