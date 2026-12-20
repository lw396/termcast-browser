package cli

import (
	"os"
	"slices"

	"github.com/lw396/termcast-browser/internal/plugin"
	"github.com/lw396/termcast-browser/internal/setup"
	"github.com/urfave/cli/v2"
)

var doctorExtraChecks []setup.DoctorCheckFunc

func RegisterDoctorCheck(fn setup.DoctorCheckFunc) {
	if fn != nil {
		doctorExtraChecks = append(doctorExtraChecks, fn)
	}
}

func doctorCommand() *cli.Command {
	return &cli.Command{
		Name:   "doctor",
		Usage:  "Diagnose browser, shared libraries, ffmpeg, terminal Kitty Graphics, and plugin status",
		Action: runDoctor,
	}
}

func runDoctor(c *cli.Context) error {
	extra := slices.Concat(plugin.DefaultRegistry().DoctorCheckFuncs(), doctorExtraChecks)
	report := setup.RunDoctor(c.Context, setup.DoctorOptions{
		Stdin:         os.Stdin,
		Stdout:        c.App.Writer,
		ProbeTerminal: true,
		ExtraChecks:   extra,
	})
	setup.FormatDoctorReport(c.App.Writer, report)
	return nil
}
