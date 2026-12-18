package cli

import (
	"os"

	"github.com/lw396/termcast-browser/internal/serve"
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
				Value: serve.DefaultSocketPath(),
			},
			&cli.BoolFlag{
				Name:  "no-autostart",
				Usage: "Do not automatically start `termcast-browser serve` if it is not running",
			},
		},
		Action: func(c *cli.Context) error {
			return serve.RunConnect(c.Context, serve.ConnectConfig{
				SocketPath: c.String("socket"),
				AutoStart:  !c.Bool("no-autostart"),
				Stdin:      os.Stdin,
				Stdout:     os.Stdout,
			})
		},
	}
}
