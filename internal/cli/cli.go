package cli

import (
	"context"
	"os"

	"github.com/urfave/cli/v2"
)

func Run(ctx context.Context, args []string) error {
	app := &cli.App{
		Name:   "termcast-browser",
		Usage:  "Low-latency remote browser viewer and takeover inside your terminal",
		Writer: os.Stdout,
		Commands: []*cli.Command{
			serveCommand(),
			handshakeCommand(),
			attachCommand(),
		},
	}
	return app.RunContext(ctx, args)
}
