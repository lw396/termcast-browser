package cli

import (
	"context"
	"io"
	"os"

	"github.com/lw396/termcast-browser/internal/version"
	"github.com/urfave/cli/v2"
)

func Run(ctx context.Context, args []string) error {
	return RunWithWriter(ctx, args, os.Stdout)
}

func RunWithWriter(ctx context.Context, args []string, stdout io.Writer) error {
	if stdout == nil {
		stdout = os.Stdout
	}
	app := &cli.App{
		Name:    "termcast-browser",
		Usage:   "Personal browser shared by human and AI agents inside your terminal",
		Version: version.String(),
		Writer:  stdout,
		Flags:   localAttachFlags(),
		Action:  runDefaultAttach,
		Commands: []*cli.Command{
			serveCommand(),
			connectCommand(),
			attachCommand(),
		},
	}
	return app.RunContext(ctx, args)
}
