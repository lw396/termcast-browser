package plugin

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	rexplugin "github.com/lw396/termcast-browser/plugins/rex"
)

const (
	rexAdapterName      = "rex"
	rexDefaultKey       = "shift+ctrl+b"
	rexDefaultRatio     = 50
	rexManagedLuaName   = "termcast-browser.lua"
	rexCommentPrefix    = "--"
	defaultTermcastBin  = "termcast-browser"
)

type RexAdapter struct{}

func NewRexAdapter() *RexAdapter {
	return &RexAdapter{}
}

func (a *RexAdapter) Name() string {
	return rexAdapterName
}

func (a *RexAdapter) ConfigPath() string {
	if custom := strings.TrimSpace(os.Getenv("REX_CONFIG")); custom != "" {
		return custom
	}
	return filepath.Join(userConfigDir(), "rex", "init.lua")
}

func (a *RexAdapter) ScriptPath() string {
	return filepath.Join(filepath.Dir(a.ConfigPath()), rexManagedLuaName)
}

func (a *RexAdapter) Detect(_ context.Context) DetectResult {
	cfgPath := a.ConfigPath()
	if binPath, err := exec.LookPath("rex"); err == nil {
		return DetectResult{
			Detected:   true,
			BinaryPath: binPath,
			ConfigPath: cfgPath,
		}
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("TERM_PROGRAM")), "rex") {
		return DetectResult{
			Detected:   true,
			ConfigPath: cfgPath,
			Reason:     "TERM_PROGRAM=rex",
		}
	}
	return DetectResult{
		Detected:   false,
		ConfigPath: cfgPath,
	}
}

func (a *RexAdapter) Install(_ context.Context, opts InstallOptions) (InstallResult, error) {
	cfgPath, scriptPath := a.ConfigPath(), a.ScriptPath()
	existingCfg, err := readOptionalFile(cfgPath)
	if err != nil {
		return InstallResult{}, err
	}
	existingScript, err := readOptionalFile(scriptPath)
	if err != nil {
		return InstallResult{}, err
	}
	edit, err := UpsertMarkerBlock(existingCfg, rexCommentPrefix, formatRexBlock(scriptPath, opts))
	if err != nil {
		return InstallResult{}, err
	}
	scriptChanged := !bytes.Equal([]byte(existingScript), rexplugin.EmbeddedInitLua)

	res := InstallResult{
		Name:       rexAdapterName,
		ConfigPath: cfgPath,
		ScriptPath: scriptPath,
		Changed:    edit.Changed || scriptChanged,
		DryRun:     opts.DryRun,
	}
	if opts.DryRun {
		res.Preview = buildRexDryRunPreview(rexPreviewSpec{
			cfgPath: cfgPath, scriptPath: scriptPath,
			beforeCfg: existingCfg, afterCfg: edit.Content,
			scriptTouched: scriptChanged,
		})
		return res, nil
	}
	if !res.Changed {
		return res, nil
	}
	backupPath, err := applyRexInstall(rexInstallSpec{
		cfgPath: cfgPath, scriptPath: scriptPath, nextCfg: edit.Content,
		cfgChanged: edit.Changed, scriptChanged: scriptChanged,
	})
	if err != nil {
		return InstallResult{}, err
	}
	res.BackupPath = backupPath
	return res, nil
}

type rexInstallSpec struct {
	cfgPath       string
	scriptPath    string
	nextCfg       string
	cfgChanged    bool
	scriptChanged bool
}

func applyRexInstall(spec rexInstallSpec) (string, error) {
	if spec.scriptChanged {
		if err := os.MkdirAll(filepath.Dir(spec.scriptPath), 0o755); err != nil {
			return "", fmt.Errorf("plugin/rex: create script dir: %w", err)
		}
		if err := writeFileAtomic(spec.scriptPath, rexplugin.EmbeddedInitLua, 0o644); err != nil {
			return "", err
		}
	}
	if !spec.cfgChanged {
		return "", nil
	}
	return ApplyConfigEdit(spec.cfgPath, spec.nextCfg, false)
}

func (a *RexAdapter) Uninstall(_ context.Context, opts UninstallOptions) (UninstallResult, error) {
	cfgPath := a.ConfigPath()
	scriptPath := a.ScriptPath()

	existingCfg, err := readOptionalFile(cfgPath)
	if err != nil {
		return UninstallResult{}, err
	}
	edit, err := RemoveMarkerBlock(existingCfg, rexCommentPrefix)
	if err != nil {
		return UninstallResult{}, err
	}
	scriptExists := fileExists(scriptPath)
	removed := edit.Changed || scriptExists

	res := UninstallResult{
		Name:       rexAdapterName,
		ConfigPath: cfgPath,
		ScriptPath: scriptPath,
		Removed:    removed,
		DryRun:     opts.DryRun,
	}
	if opts.DryRun {
		if removed {
			res.Preview = buildRexUninstallPreview(rexPreviewSpec{
				cfgPath: cfgPath, scriptPath: scriptPath,
				beforeCfg: existingCfg, afterCfg: edit.Content,
				scriptTouched: scriptExists,
			})
		}
		return res, nil
	}
	if !removed {
		return res, nil
	}

	if edit.Changed {
		backupPath, err := RemoveOrWriteConfig(cfgPath, edit.Content, false)
		if err != nil {
			return UninstallResult{}, err
		}
		res.BackupPath = backupPath
	}
	if scriptExists {
		if err := os.Remove(scriptPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return UninstallResult{}, fmt.Errorf("plugin/rex: remove script %s: %w", scriptPath, err)
		}
	}
	return res, nil
}

func (a *RexAdapter) Status(ctx context.Context) StatusResult {
	det := a.Detect(ctx)
	cfgPath := det.ConfigPath
	scriptPath := a.ScriptPath()
	existingCfg, err := readOptionalFile(cfgPath)
	installed := err == nil && HasMarkerBlock(existingCfg, rexCommentPrefix) && fileExists(scriptPath)

	return StatusResult{
		Name:       rexAdapterName,
		Detected:   det.Detected,
		Installed:  installed,
		BinaryPath: det.BinaryPath,
		ConfigPath: cfgPath,
		ScriptPath: scriptPath,
	}
}

func formatRexBlock(scriptPath string, opts InstallOptions) string {
	key := cmp.Or(strings.TrimSpace(opts.Key), rexDefaultKey)
	bin := cmp.Or(strings.TrimSpace(opts.BinaryPath), defaultTermcastBin)
	return fmt.Sprintf(
		"dofile(%q).setup({\n  key = %q,\n  ratio = %d,\n  bin = %q,\n})",
		filepath.ToSlash(scriptPath),
		key,
		rexDefaultRatio,
		bin,
	)
}

type rexPreviewSpec struct {
	cfgPath       string
	scriptPath    string
	beforeCfg     string
	afterCfg      string
	scriptTouched bool
}

func buildRexDryRunPreview(spec rexPreviewSpec) string {
	var b strings.Builder
	if spec.scriptTouched {
		_, _ = fmt.Fprintf(&b, "write embedded Rex Lua plugin: %s (%d bytes)\n", spec.scriptPath, len(rexplugin.EmbeddedInitLua))
	}
	b.WriteString(FormatDryRunPreview(spec.cfgPath, spec.beforeCfg, spec.afterCfg))
	return b.String()
}

func buildRexUninstallPreview(spec rexPreviewSpec) string {
	var b strings.Builder
	if spec.scriptTouched {
		_, _ = fmt.Fprintf(&b, "remove embedded Rex Lua plugin: %s\n", spec.scriptPath)
	}
	if spec.beforeCfg != spec.afterCfg {
		b.WriteString(FormatDryRunPreview(spec.cfgPath, spec.beforeCfg, spec.afterCfg))
	}
	return b.String()
}

func readOptionalFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("plugin: read %s: %w", path, err)
	}
	return string(data), nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
