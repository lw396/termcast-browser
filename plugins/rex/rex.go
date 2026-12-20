package rex

import (
	"context"
	_ "embed"
	json "encoding/json/v2"
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
)

//go:embed init.lua
var EmbeddedInitLua []byte

type ConfigCheckReport struct {
	Exists      bool  `json:"exists"`
	Bindings    int   `json:"bindings"`
	Actions     []any `json:"actions"`
	Diagnostics []any `json:"diagnostics"`
}

func PluginPath() string {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "init.lua"
	}
	return filepath.Join(filepath.Dir(file), "init.lua")
}

func CheckConfig(ctx context.Context, rexBin, configPath string) (ConfigCheckReport, error) {
	out, err := exec.CommandContext(ctx, rexBin, "config", "check", "--json", configPath).CombinedOutput()
	if err != nil {
		return ConfigCheckReport{}, fmt.Errorf("rex config check: %w\n%s", err, string(out))
	}
	var report ConfigCheckReport
	if err := json.Unmarshal(out, &report); err != nil {
		return ConfigCheckReport{}, fmt.Errorf("decode rex config check: %w", err)
	}
	return report, nil
}

func RunLua(ctx context.Context, rexBin, script string) ([]byte, error) {
	out, err := exec.CommandContext(ctx, rexBin, "do", "-e", script, "--json").CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("rex do: %w\n%s", err, string(out))
	}
	return out, nil
}
