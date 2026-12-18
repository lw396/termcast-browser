package cli

import (
	"context"
	"os"

	"github.com/urfave/cli/v2"
)

func Run(ctx context.Context, args []string) error {
	app := &cli.App{
		Name:   "termcast-browser",
		Usage:  "Remote personal browser shared by human and AI agents inside your terminal",
		Writer: os.Stdout,
		Commands: []*cli.Command{
			serveCommand(),
			connectCommand(),
			attachCommand(),
		},
	}
	return app.RunContext(ctx, args)
}
