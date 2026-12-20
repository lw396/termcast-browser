package cli

import (
	"cmp"
	"context"
	"io"
	"os"

	"github.com/lw396/termcast-browser/internal/version"
	"github.com/urfave/cli/v2"
)

type appIO struct {
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
}

func Run(ctx context.Context, args []string) error {
	return RunWithWriter(ctx, args, os.Stdout)
}

func RunWithWriter(ctx context.Context, args []string, stdout io.Writer) error {
	return runWithIO(ctx, args, appIO{stdout: stdout, stderr: os.Stderr})
}

func runWithIO(ctx context.Context, args []string, streams appIO) error {
	app := &cli.App{
		Name:      "termcast-browser",
		Usage:     "Personal browser shared by human and AI agents inside your terminal",
		Version:   version.String(),
		Reader:    cmp.Or[io.Reader](streams.stdin, os.Stdin),
		Writer:    cmp.Or[io.Writer](streams.stdout, os.Stdout),
		ErrWriter: cmp.Or[io.Writer](streams.stderr, os.Stderr),
		Flags:     localAttachFlags(),
		Action:    runDefaultAttach,
		Commands: []*cli.Command{
			serveCommand(),
			connectCommand(),
			attachCommand(),
			setupCommand(),
			doctorCommand(),
			pluginCommand(),
		},
	}
	return app.RunContext(ctx, args)
}
