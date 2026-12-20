package cli

import (
	"context"
	"io"
	"os"

	"github.com/urfave/cli/v2"
)

type appIO struct {
	stdout io.Writer
	stderr io.Writer
}

func Run(ctx context.Context, args []string) error {
	return runWithIO(ctx, args, appIO{stdout: os.Stdout, stderr: os.Stderr})
}

func runWithIO(ctx context.Context, args []string, streams appIO) error {
	app := &cli.App{
		Name:      "termcast-browser",
		Usage:     "Personal browser shared by human and AI agents inside your terminal",
		Writer:    streams.stdout,
		ErrWriter: streams.stderr,
		Flags:     localAttachFlags(),
		Action:    runDefaultAttach,
		Commands: []*cli.Command{
			serveCommand(),
			connectCommand(),
			attachCommand(),
			setupCommand(),
			doctorCommand(),
		},
	}
	return app.RunContext(ctx, args)
}
