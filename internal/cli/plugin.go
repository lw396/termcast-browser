package cli

import (
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/lw396/termcast-browser/internal/plugin"
	"github.com/urfave/cli/v2"
)

func pluginCommand() *cli.Command {
	return &cli.Command{
		Name:  "plugin",
		Usage: "Invoke terminal multiplexer plugin adapters",
		Subcommands: []*cli.Command{
			pluginOpenCommand(),
		},
	}
}

func pluginOpenCommand() *cli.Command {
	return &cli.Command{
		Name:            "open",
		Usage:           "Invoke a multiplexer adapter's runtime open action (e.g. herdr)",
		ArgsUsage:       "<adapter> [flags]",
		SkipFlagParsing: true,
		Action:          runPluginOpen,
	}
}

type parsedPluginOpenArgs struct {
	adapter string
	opts    plugin.OpenOptions
	showHelp bool
}

func parsePluginOpenArgs(raw []string) (parsedPluginOpenArgs, error) {
	fs := flag.NewFlagSet("plugin open", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var out parsedPluginOpenArgs
	fs.StringVar(&out.opts.Mode, "mode", plugin.HerdrModeSplit, "Open mode for supported adapters (split or popup)")
	fs.StringVar(&out.opts.Host, "host", "", "Explicit SSH host override (skips pane process detection)")
	fs.StringVar(&out.opts.PaneID, "pane", "", "Explicit multiplexer pane ID to inspect and split")
	fs.Float64Var(&out.opts.Ratio, "ratio", 0.5, "Split width ratio (0.01..0.99 or 1..99)")
	fs.StringVar(&out.opts.Bin, "bin", "", "Path to termcast-browser binary to invoke")
	fs.StringVar(&out.opts.HerdrBin, "herdr-bin", "herdr", "Path to herdr CLI binary")
	fs.BoolVar(&out.opts.DryRun, "dry-run", false, "Print planned open commands without executing them")
	fs.BoolVar(&out.showHelp, "help", false, "Show help")
	fs.BoolVar(&out.showHelp, "h", false, "Show help")

	if err := fs.Parse(reorderFlagSetArgs(fs, raw)); err != nil {
		return parsedPluginOpenArgs{}, err
	}
	if out.showHelp {
		return out, nil
	}
	if fs.NArg() != 1 {
		return parsedPluginOpenArgs{}, fmt.Errorf("expected exactly one adapter name (e.g. `termcast-browser plugin open herdr`)")
	}
	out.adapter = fs.Arg(0)
	return out, nil
}

type boolFlagChecker interface {
	IsBoolFlag() bool
}

func reorderFlagSetArgs(fs *flag.FlagSet, raw []string) []string {
	valueFlags := make(map[string]bool)
	fs.VisitAll(func(f *flag.Flag) {
		if bf, ok := f.Value.(boolFlagChecker); ok && bf.IsBoolFlag() {
			return
		}
		valueFlags["-"+f.Name] = true
		valueFlags["--"+f.Name] = true
	})

	var flags, pos []string
	for i := 0; i < len(raw); i++ {
		arg := raw[i]
		if arg == "--" {
			pos = append(pos, raw[i+1:]...)
			break
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			flags = append(flags, arg)
			if valueFlags[arg] && i+1 < len(raw) {
				i++
				flags = append(flags, raw[i])
			}
			continue
		}
		pos = append(pos, arg)
	}
	return append(flags, pos...)
}

func runPluginOpen(c *cli.Context) error {
	parsed, err := parsePluginOpenArgs(c.Args().Slice())
	if err != nil {
		return err
	}
	if parsed.showHelp {
		_, _ = fmt.Fprintln(c.App.Writer, "Usage: termcast-browser plugin open <adapter> [--mode split|popup] [--host <ssh-host>] [--pane <id>] [--ratio 0.5] [--bin <path>] [--herdr-bin <path>] [--dry-run]")
		return nil
	}

	opts := parsed.opts
	opts.Stdin = c.App.Reader
	opts.Stdout = c.App.Writer
	opts.Stderr = c.App.ErrWriter

	res, err := plugin.DefaultRegistry().Open(c.Context, parsed.adapter, opts)
	if err != nil {
		return err
	}
	if opts.DryRun {
		printPluginOpenDryRun(c.App.Writer, res)
	}
	return nil
}

func printPluginOpenDryRun(w io.Writer, res plugin.OpenResult) {
	_, _ = fmt.Fprintf(w, "Adapter: %s (mode=%s, target=%s)\n", res.Adapter, res.Mode, res.Target)
	for _, argv := range res.Commands {
		_, _ = fmt.Fprintf(w, "  %s\n", strings.Join(argv, " "))
	}
}
