package plugin

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/lw396/termcast-browser/internal/paths"
)

const (
	herdrAdapterName   = "herdr"
	herdrDefaultKey    = "ctrl+shift+b"
	herdrCommentPrefix = "#"
	HerdrModeSplit     = "split"
	HerdrModePopup     = "popup"
)

type HerdrAdapter struct{}

func NewHerdrAdapter() *HerdrAdapter {
	return &HerdrAdapter{}
}

func (a *HerdrAdapter) Name() string {
	return herdrAdapterName
}

func (a *HerdrAdapter) ConfigPath() string {
	if custom := strings.TrimSpace(os.Getenv("HERDR_CONFIG_PATH")); custom != "" {
		return custom
	}
	return filepath.Join(paths.ConfigDir(), "herdr", "config.toml")
}

func (a *HerdrAdapter) Detect(_ context.Context) DetectResult {
	cfgPath := a.ConfigPath()
	if binPath, err := exec.LookPath("herdr"); err == nil {
		return DetectResult{
			Detected:   true,
			BinaryPath: binPath,
			ConfigPath: cfgPath,
		}
	}
	if strings.TrimSpace(os.Getenv("HERDR_ENV")) == "1" {
		return DetectResult{
			Detected:   true,
			ConfigPath: cfgPath,
		}
	}
	return DetectResult{
		Detected:   false,
		ConfigPath: cfgPath,
	}
}

func (a *HerdrAdapter) Install(_ context.Context, opts InstallOptions) (InstallResult, error) {
	mode, err := normalizeHerdrMode(opts.Mode)
	if err != nil {
		return InstallResult{}, err
	}
	cfgPath := a.ConfigPath()
	existing, err := readOptionalFile(cfgPath)
	if err != nil {
		return InstallResult{}, err
	}
	body := formatHerdrBlock(mode, opts)
	edit, err := UpsertMarkerBlock(existing, herdrCommentPrefix, body)
	if err != nil {
		return InstallResult{}, err
	}

	res := InstallResult{
		Name:       herdrAdapterName,
		ConfigPath: cfgPath,
		Changed:    edit.Changed,
		DryRun:     opts.DryRun,
	}
	if opts.DryRun {
		res.Preview = FormatDryRunPreview(cfgPath, existing, edit.Content)
		return res, nil
	}
	if !edit.Changed {
		return res, nil
	}
	backupPath, err := ApplyConfigEdit(cfgPath, edit.Content)
	if err != nil {
		return InstallResult{}, err
	}
	res.BackupPath = backupPath
	return res, nil
}

func (a *HerdrAdapter) Uninstall(_ context.Context, opts UninstallOptions) (UninstallResult, error) {
	cfgPath := a.ConfigPath()
	existing, err := readOptionalFile(cfgPath)
	if err != nil {
		return UninstallResult{}, err
	}
	edit, err := RemoveMarkerBlock(existing, herdrCommentPrefix)
	if err != nil {
		return UninstallResult{}, err
	}

	res := UninstallResult{
		Name:       herdrAdapterName,
		ConfigPath: cfgPath,
		Removed:    edit.Changed,
		DryRun:     opts.DryRun,
	}
	if opts.DryRun {
		if edit.Changed {
			res.Preview = FormatDryRunPreview(cfgPath, existing, edit.Content)
		}
		return res, nil
	}
	if !edit.Changed {
		return res, nil
	}
	backupPath, err := RemoveOrWriteConfig(cfgPath, edit.Content)
	if err != nil {
		return UninstallResult{}, err
	}
	res.BackupPath = backupPath
	return res, nil
}

func (a *HerdrAdapter) Status(ctx context.Context) StatusResult {
	det := a.Detect(ctx)
	cfgPath := det.ConfigPath
	existing, err := readOptionalFile(cfgPath)
	installed := err == nil && HasMarkerBlock(existing, herdrCommentPrefix)
	mode := ""
	if installed {
		mode = detectHerdrBlockMode(existing)
	}
	return StatusResult{
		Name:       herdrAdapterName,
		Detected:   det.Detected,
		Installed:  installed,
		BinaryPath: det.BinaryPath,
		ConfigPath: cfgPath,
		Mode:       mode,
	}
}

func normalizeHerdrMode(raw string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(raw))
	if mode == "" || mode == HerdrModeSplit {
		return HerdrModeSplit, nil
	}
	if mode == HerdrModePopup {
		return HerdrModePopup, nil
	}
	return "", fmt.Errorf("plugin/herdr: unsupported mode %q (expected %q or %q)", raw, HerdrModeSplit, HerdrModePopup)
}

func formatHerdrBlock(mode string, opts InstallOptions) string {
	key := cmp.Or(strings.TrimSpace(opts.Key), herdrDefaultKey)
	bin := cmp.Or(strings.TrimSpace(opts.BinaryPath), defaultTermcastBin)
	if mode == HerdrModePopup {
		cmd := ShellQuoteCommand([]string{bin, "plugin", "open", "herdr", "--mode", HerdrModePopup})
		return fmt.Sprintf(
			"[[keys.command]]\nkey = %q\ntype = \"popup\"\ncommand = %q\nwidth = \"90%%\"\nheight = \"90%%\"",
			key,
			cmd,
		)
	}
	cmd := ShellQuoteCommand([]string{bin, "plugin", "open", "herdr"})
	return fmt.Sprintf(
		"[[keys.command]]\nkey = %q\ntype = \"shell\"\ncommand = %q",
		key,
		cmd,
	)
}

func detectHerdrBlockMode(content string) string {
	rng, err := locateMarkerRange(content, herdrCommentPrefix)
	if err != nil || !rng.found {
		return ""
	}
	block := content[rng.startIdx:rng.endLineEnd]
	if strings.Contains(block, `type = "popup"`) || strings.Contains(block, "--mode popup") {
		return HerdrModePopup
	}
	return HerdrModeSplit
}
