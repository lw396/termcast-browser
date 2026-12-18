package cli

import (
	"context"
	"os"

	"github.com/urfave/cli/v2"
)

func Run(ctx context.Context, args []string) error {
	out := os.Stdout
	if out == nil {
		out = os.Stdout
	}

	app := &cli.App{
		Name:     "termcast-browser",
		Usage:    "",
		Writer:   out,
		Commands: []*cli.Command{},
	}
	return app.RunContext(ctx, args)
}
