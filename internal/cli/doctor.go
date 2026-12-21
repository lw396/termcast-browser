package cli

import (
	"context"
	"fmt"
	"strings"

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
		Stdin:         c.App.Reader,
		Stdout:        c.App.Writer,
		ProbeTerminal: true,
		ExtraChecks:   pluginDoctorChecks(plugin.DefaultRegistry()),
	})
	setup.FormatDoctorReport(c.App.Writer, report)
	return nil
}

func pluginDoctorChecks(reg *plugin.Registry) []setup.DoctorCheckFunc {
	adapters := reg.All()
	fns := make([]setup.DoctorCheckFunc, 0, len(adapters))
	for _, adapter := range adapters {
		fns = append(fns, func(ctx context.Context) setup.CheckResult {
			return pluginStatusToDoctorCheck(adapter.Status(ctx))
		})
	}
	return fns
}

func pluginStatusToDoctorCheck(st plugin.StatusResult) setup.CheckResult {
	checkName := fmt.Sprintf("Plugin (%s)", st.Name)
	if st.Installed && st.Detected {
		return setup.CheckResult{
			Name:    checkName,
			Status:  setup.StatusOK,
			Summary: fmt.Sprintf("installed (%s)", st.ConfigPath),
			Detail:  formatPluginStatusDetail(st),
		}
	}
	if st.Installed && !st.Detected {
		return setup.CheckResult{
			Name:    checkName,
			Status:  setup.StatusWarn,
			Summary: fmt.Sprintf("installed, %s binary not found in PATH", st.Name),
			Detail:  fmt.Sprintf("config=%s", st.ConfigPath),
		}
	}
	if st.Detected {
		return setup.CheckResult{
			Name:    checkName,
			Status:  setup.StatusInfo,
			Summary: fmt.Sprintf("not installed (%s detected)", st.Name),
			Detail:  formatPluginStatusDetail(st),
			Hint:    fmt.Sprintf("Run `termcast-browser setup --plugin %s` to install", st.Name),
		}
	}
	return setup.CheckResult{
		Name:    checkName,
		Status:  setup.StatusInfo,
		Summary: "not detected",
	}
}

func formatPluginStatusDetail(st plugin.StatusResult) string {
	var parts []string
	if st.BinaryPath != "" {
		parts = append(parts, "binary="+st.BinaryPath)
	}
	if st.Mode != "" {
		parts = append(parts, "mode="+st.Mode)
	}
	if st.ScriptPath != "" {
		parts = append(parts, "script="+st.ScriptPath)
	}
	return strings.Join(parts, ", ")
}
