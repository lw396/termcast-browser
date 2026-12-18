package cli

import (
	"os"

	"github.com/lw396/termcast-browser/internal/serve"
	"github.com/urfave/cli/v2"
)

func handshakeCommand() *cli.Command {
	return &cli.Command{
		Name:  "handshake",
		Usage: "Exchange WebRTC SDP Offer/Answer over stdin/stdout with the local serve daemon",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:  "socket",
				Usage: "Local Unix Domain Socket path of the serve daemon",
				Value: serve.DefaultSocketPath(),
			},
			&cli.BoolFlag{
				Name:  "no-autostart",
				Usage: "Do not automatically start `termcast-browser serve` if it is not running",
			},
		},
		Action: func(c *cli.Context) error {
			return serve.RunHandshake(c.Context, serve.HandshakeConfig{
				SocketPath: c.String("socket"),
				AutoStart:  !c.Bool("no-autostart"),
				Stdin:      os.Stdin,
				Stdout:     os.Stdout,
			})
		},
	}
}
