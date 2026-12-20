package cli

import (
	"os"

	"github.com/lw396/termcast-browser/internal/plugin"
	"github.com/lw396/termcast-browser/internal/setup"
	"github.com/urfave/cli/v2"
)

func doctorCommand() *cli.Command {
	return &cli.Command{
		Name:   "doctor",
		Usage:  "Diagnose browser, shared libraries, ffmpeg, terminal Kitty Graphics, and plugin status",
		Action: runDoctor,
	}
}

func runDoctor(c *cli.Context) error {
	report := setup.RunDoctor(c.Context, setup.DoctorOptions{
		Stdin:         os.Stdin,
		Stdout:        c.App.Writer,
		ProbeTerminal: true,
		ExtraChecks:   plugin.DefaultRegistry().DoctorCheckFuncs(),
	})
	setup.FormatDoctorReport(c.App.Writer, report)
	return nil
}
