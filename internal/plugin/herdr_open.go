package plugin

import (
	"cmp"
	"context"
	json "encoding/json/v2"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

type herdrProcessEntry struct {
	PID     int      `json:"pid"`
	Name    string   `json:"name"`
	Argv0   string   `json:"argv0"`
	Argv    []string `json:"argv"`
	Cmdline string   `json:"cmdline"`
}

type herdrPaneProcessInfo struct {
	PaneID              string              `json:"pane_id"`
	ShellPID            int                 `json:"shell_pid"`
	ForegroundProcesses []herdrProcessEntry `json:"foreground_processes"`
}

type herdrProcessInfoEnvelope struct {
	Result *struct {
		ProcessInfo *herdrPaneProcessInfo `json:"process_info"`
	} `json:"result"`
	ProcessInfo         *herdrPaneProcessInfo `json:"process_info"`
	PaneID              string                `json:"pane_id"`
	ForegroundProcesses []herdrProcessEntry   `json:"foreground_processes"`
}

type herdrPaneInfo struct {
	PaneID string `json:"pane_id"`
}

type herdrPaneSplitEnvelope struct {
	Result *struct {
		Pane *herdrPaneInfo `json:"pane"`
	} `json:"result"`
	Pane   *herdrPaneInfo `json:"pane"`
	PaneID string         `json:"pane_id"`
}

type herdrOpenTarget struct {
	paneID   string
	host     string
	herdrBin string
	ratio    float64
}

func (a *HerdrAdapter) Open(ctx context.Context, opts OpenOptions) (OpenResult, error) {
	mode, err := normalizeHerdrMode(opts.Mode)
	if err != nil {
		return OpenResult{}, err
	}
	ratio, err := normalizeHerdrRatio(opts.Ratio)
	if err != nil {
		return OpenResult{}, err
	}

	herdrBin := cmp.Or(strings.TrimSpace(opts.HerdrBin), "herdr")
	target := resolveHerdrTarget(ctx, opts, herdrBin, ratio)
	if mode == HerdrModePopup {
		return runHerdrPopup(ctx, opts, target)
	}
	return runHerdrSplit(ctx, opts, target)
}

func resolveHerdrTarget(ctx context.Context, opts OpenOptions, herdrBin string, ratio float64) herdrOpenTarget {
	paneID := cmp.Or(strings.TrimSpace(opts.PaneID), strings.TrimSpace(os.Getenv("HERDR_PANE_ID")))
	host := strings.TrimSpace(opts.Host)
	if host == "" {
		info, ok := queryHerdrProcessInfo(ctx, herdrBin, paneID)
		if ok {
			paneID = cmp.Or(paneID, strings.TrimSpace(info.PaneID))
			host = extractHerdrSSHHost(ctx, info)
		}
	}
	return herdrOpenTarget{
		paneID:   paneID,
		host:     host,
		herdrBin: herdrBin,
		ratio:    ratio,
	}
}

func runHerdrPopup(ctx context.Context, opts OpenOptions, target herdrOpenTarget) (OpenResult, error) {
	bin := resolvePopupBinary(opts.Bin)
	attachArgv := buildAttachArgv(bin, target.host)
	res := OpenResult{
		Adapter:  herdrAdapterName,
		Mode:     HerdrModePopup,
		Target:   cmp.Or(target.host, "local"),
		PaneID:   target.paneID,
		Commands: [][]string{attachArgv},
	}
	if opts.DryRun {
		return res, nil
	}

	cmd := exec.CommandContext(ctx, attachArgv[0], attachArgv[1:]...)
	cmd.Stdin = cmp.Or[io.Reader](opts.Stdin, os.Stdin)
	cmd.Stdout = cmp.Or[io.Writer](opts.Stdout, os.Stdout)
	cmd.Stderr = cmp.Or[io.Writer](opts.Stderr, os.Stderr)
	if err := cmd.Run(); err != nil {
		return res, fmt.Errorf("plugin/herdr: popup attach failed: %w", err)
	}
	return res, nil
}

func runHerdrSplit(ctx context.Context, opts OpenOptions, target herdrOpenTarget) (OpenResult, error) {
	bin := cmp.Or(strings.TrimSpace(opts.Bin), defaultTermcastBin)
	attachArgv := buildAttachArgv(bin, target.host)
	runCmdStr := ShellQuoteCommand(append([]string{"exec"}, attachArgv...))

	splitArgs := buildHerdrSplitArgs(target)
	if opts.DryRun {
		runArgs := []string{target.herdrBin, "pane", "run", "<new-pane>", runCmdStr}
		return OpenResult{
			Adapter:  herdrAdapterName,
			Mode:     HerdrModeSplit,
			Target:   cmp.Or(target.host, "local"),
			PaneID:   target.paneID,
			Commands: [][]string{splitArgs, runArgs},
		}, nil
	}

	splitOut, err := exec.CommandContext(ctx, splitArgs[0], splitArgs[1:]...).CombinedOutput()
	if err != nil {
		return OpenResult{}, fmt.Errorf("plugin/herdr: pane split failed: %w\n%s", err, strings.TrimSpace(string(splitOut)))
	}
	newPaneID, err := parseHerdrSplitPaneID(splitOut)
	if err != nil {
		return OpenResult{}, err
	}

	runArgs := []string{target.herdrBin, "pane", "run", newPaneID, runCmdStr}
	runOut, err := exec.CommandContext(ctx, runArgs[0], runArgs[1:]...).CombinedOutput()
	if err != nil {
		return OpenResult{}, fmt.Errorf("plugin/herdr: pane run failed: %w\n%s", err, strings.TrimSpace(string(runOut)))
	}
	return OpenResult{
		Adapter:  herdrAdapterName,
		Mode:     HerdrModeSplit,
		Target:   cmp.Or(target.host, "local"),
		PaneID:   newPaneID,
		Commands: [][]string{splitArgs, runArgs},
	}, nil
}

func buildHerdrSplitArgs(target herdrOpenTarget) []string {
	args := []string{
		target.herdrBin, "pane", "split",
		"--direction", "right",
		"--ratio", fmt.Sprintf("%.2f", target.ratio),
		"--focus",
	}
	if target.paneID != "" {
		return append(args, "--pane", target.paneID)
	}
	return append(args, "--current")
}

func buildAttachArgv(bin, host string) []string {
	if host != "" {
		return []string{bin, "attach", host}
	}
	return []string{bin, "attach"}
}

func resolvePopupBinary(configured string) string {
	if trimmed := strings.TrimSpace(configured); trimmed != "" {
		return trimmed
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		return exe
	}
	return defaultTermcastBin
}

func queryHerdrProcessInfo(ctx context.Context, herdrBin, paneID string) (herdrPaneProcessInfo, bool) {
	candidates := [][]string{
		{"pane", "process-info", "--current"},
		{"pane", "process-info"},
	}
	if paneID != "" {
		candidates = [][]string{
			{"pane", "process-info", "--pane", paneID},
		}
	}
	for _, args := range candidates {
		out, err := exec.CommandContext(ctx, herdrBin, args...).Output()
		if err != nil {
			continue
		}
		if info, ok := decodeHerdrProcessInfo(out); ok {
			return info, true
		}
	}
	return herdrPaneProcessInfo{}, false
}

func decodeHerdrProcessInfo(raw []byte) (herdrPaneProcessInfo, bool) {
	var env herdrProcessInfoEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return herdrPaneProcessInfo{}, false
	}
	if env.Result != nil && env.Result.ProcessInfo != nil {
		return *env.Result.ProcessInfo, true
	}
	if env.ProcessInfo != nil {
		return *env.ProcessInfo, true
	}
	if env.PaneID != "" || len(env.ForegroundProcesses) > 0 {
		return herdrPaneProcessInfo{
			PaneID:              env.PaneID,
			ForegroundProcesses: env.ForegroundProcesses,
		}, true
	}
	return herdrPaneProcessInfo{}, false
}

func extractHerdrSSHHost(ctx context.Context, info herdrPaneProcessInfo) string {
	for _, proc := range info.ForegroundProcesses {
		if host := ParseSSHArgv(proc.Argv); host != "" {
			return host
		}
		if host := ParseSSHCmdline(proc.Cmdline); host != "" {
			return host
		}
		if (IsSSHBinary(proc.Name) || IsSSHBinary(proc.Argv0)) && proc.PID > 0 {
			if host := ParseSSHCmdline(ReadProcessCmdline(ctx, proc.PID)); host != "" {
				return host
			}
		}
	}
	return ""
}

func parseHerdrSplitPaneID(raw []byte) (string, error) {
	var env herdrPaneSplitEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return "", fmt.Errorf("plugin/herdr: decode pane split response: %w", err)
	}
	if env.Result != nil && env.Result.Pane != nil && env.Result.Pane.PaneID != "" {
		return env.Result.Pane.PaneID, nil
	}
	if env.Pane != nil && env.Pane.PaneID != "" {
		return env.Pane.PaneID, nil
	}
	if env.PaneID != "" {
		return env.PaneID, nil
	}
	return "", fmt.Errorf("plugin/herdr: pane split response missing pane_id: %s", strings.TrimSpace(string(raw)))
}

func normalizeHerdrRatio(raw float64) (float64, error) {
	if raw == 0 {
		return 0.5, nil
	}
	ratio := raw
	if ratio > 1 && ratio < 100 {
		ratio /= 100
	}
	if ratio <= 0 || ratio >= 1 {
		return 0, fmt.Errorf("plugin/herdr: ratio must be in (0, 1) or (1, 99), got %v", raw)
	}
	return ratio, nil
}
