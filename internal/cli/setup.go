package cli

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/lw396/termcast-browser/internal/plugin"
	"github.com/lw396/termcast-browser/internal/setup"
	"github.com/urfave/cli/v2"
)

func setupCommand() *cli.Command {
	return &cli.Command{
		Name:   "setup",
		Usage:  "Check and install missing user-space dependencies (browser, ffmpeg) and multiplexer plugins",
		Flags:  setupFlags(),
		Action: runSetup,
	}
}

func setupFlags() []cli.Flag {
	return []cli.Flag{
		&cli.BoolFlag{
			Name:  "browser",
			Usage: "Check and install Chrome for Testing in user space if missing",
		},
		&cli.BoolFlag{
			Name:  "ffmpeg",
			Usage: "Check and install static ffmpeg in user space if missing",
		},
		&cli.StringFlag{
			Name:  "plugin",
			Usage: "Configure terminal multiplexer plugin(s): rex, herdr, or all (auto-detected)",
		},
		&cli.BoolFlag{
			Name:  "dry-run",
			Usage: "Preview plugin configuration changes without modifying files",
		},
		&cli.BoolFlag{
			Name:  "uninstall",
			Usage: "Remove managed plugin configuration blocks and restore cleanly",
		},
		&cli.StringFlag{
			Name:  "mode",
			Usage: "Herdr plugin open mode: split (default) or popup",
		},
		&cli.StringFlag{
			Name:  "key",
			Usage: "Custom keybinding override for plugin setup",
		},
		&cli.BoolFlag{
			Name:  "no-auto-install",
			Usage: "Verify dependencies without downloading anything",
		},
	}
}

type setupSelection struct {
	browser    bool
	ffmpeg     bool
	plugins    bool
	pluginSpec string
	dryRun     bool
	uninstall  bool
	mode       string
	key        string
}

func parseSetupSelection(c *cli.Context) setupSelection {
	sel := setupSelection{
		browser:    c.Bool("browser"),
		ffmpeg:     c.Bool("ffmpeg"),
		pluginSpec: strings.TrimSpace(c.String("plugin")),
		dryRun:     c.Bool("dry-run"),
		uninstall:  c.Bool("uninstall"),
		mode:       strings.TrimSpace(c.String("mode")),
		key:        strings.TrimSpace(c.String("key")),
	}
	pluginRequested := sel.pluginSpec != "" || sel.dryRun || sel.uninstall
	if !sel.browser && !sel.ffmpeg && !pluginRequested {
		sel.browser = true
		sel.ffmpeg = true
		sel.plugins = true
		sel.pluginSpec = "all"
		return sel
	}
	sel.plugins = pluginRequested
	return sel
}

func runSetup(c *cli.Context) error {
	sel := parseSetupSelection(c)

	if sel.browser || sel.ffmpeg {
		res, err := setup.EnsureDependencies(c.Context, setup.EnsureOptions{
			NeedBrowser:   sel.browser,
			NeedFFmpeg:    sel.ffmpeg,
			NoAutoInstall: c.Bool("no-auto-install"),
			Progress:      c.App.ErrWriter,
		})
		if err != nil {
			return err
		}
		printSetupSummary(c.App.Writer, res, sel)
	}

	if sel.plugins {
		if err := runPluginSetup(c.Context, c.App.Writer, sel); err != nil {
			return err
		}
	}
	return nil
}

func runPluginSetup(ctx context.Context, w io.Writer, sel setupSelection) error {
	reg := plugin.DefaultRegistry()
	if sel.uninstall {
		return runPluginUninstall(ctx, w, reg, sel)
	}
	adapters, err := reg.Resolve(ctx, sel.pluginSpec)
	if err != nil {
		return err
	}
	if len(adapters) == 0 {
		_, _ = fmt.Fprintf(w, "Plugins: no supported terminal multiplexers detected (%s)\n", strings.Join(reg.Names(), ", "))
		return nil
	}

	opts := plugin.InstallOptions{
		DryRun: sel.dryRun,
		Key:    sel.key,
		Mode:   sel.mode,
	}
	for _, adapter := range adapters {
		res, err := adapter.Install(ctx, opts)
		if err != nil {
			return err
		}
		printPluginInstallResult(w, res)
	}
	return nil
}

func runPluginUninstall(ctx context.Context, w io.Writer, reg *plugin.Registry, sel setupSelection) error {
	adapters, err := resolveUninstallAdapters(ctx, reg, sel.pluginSpec)
	if err != nil {
		return err
	}
	removedAny := false
	for _, adapter := range adapters {
		res, err := adapter.Uninstall(ctx, plugin.UninstallOptions{DryRun: sel.dryRun})
		if err != nil {
			return err
		}
		if res.Removed {
			removedAny = true
		}
		printPluginUninstallResult(w, res)
	}
	if !removedAny && (sel.pluginSpec == "" || strings.EqualFold(sel.pluginSpec, "all")) {
		_, _ = fmt.Fprintf(w, "Plugins: nothing to uninstall\n")
	}
	return nil
}

func resolveUninstallAdapters(ctx context.Context, reg *plugin.Registry, spec string) ([]plugin.Adapter, error) {
	trimmed := strings.ToLower(strings.TrimSpace(spec))
	if trimmed == "" || trimmed == "all" {
		return reg.All(), nil
	}
	return reg.Resolve(ctx, trimmed)
}

func printSetupSummary(w io.Writer, res setup.EnsureResult, sel setupSelection) {
	if sel.browser {
		status := "ready"
		if res.BrowserDownloaded {
			status = "installed"
		}
		_, _ = fmt.Fprintf(w, "Browser: %s (%s)\n", res.BrowserPath, status)
	}
	if sel.ffmpeg {
		status := "ready"
		if res.FFmpegDownloaded {
			status = "installed"
		}
		_, _ = fmt.Fprintf(w, "FFmpeg: %s (%s)\n", res.FFmpegPath, status)
	}
}

func printPluginInstallResult(w io.Writer, res plugin.InstallResult) {
	status := "up to date"
	switch {
	case res.DryRun && res.Changed:
		status = "dry-run (changes planned)"
	case res.DryRun:
		status = "dry-run (up to date)"
	case res.Changed:
		status = "installed"
	}
	_, _ = fmt.Fprintf(w, "Plugin (%s): %s (%s)\n", res.Name, res.ConfigPath, status)
	if res.ScriptPath != "" {
		_, _ = fmt.Fprintf(w, "  script: %s\n", res.ScriptPath)
	}
	if res.BackupPath != "" {
		_, _ = fmt.Fprintf(w, "  backup: %s\n", res.BackupPath)
	}
	if res.DryRun && res.Preview != "" {
		_, _ = fmt.Fprintf(w, "%s", res.Preview)
	}
}

func printPluginUninstallResult(w io.Writer, res plugin.UninstallResult) {
	status := "not installed"
	switch {
	case res.DryRun && res.Removed:
		status = "dry-run (would uninstall)"
	case res.Removed:
		status = "uninstalled"
	}
	_, _ = fmt.Fprintf(w, "Plugin (%s): %s (%s)\n", res.Name, res.ConfigPath, status)
	if res.BackupPath != "" {
		_, _ = fmt.Fprintf(w, "  backup: %s\n", res.BackupPath)
	}
	if res.DryRun && res.Preview != "" {
		_, _ = fmt.Fprintf(w, "%s", res.Preview)
	}
}
