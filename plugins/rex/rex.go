package rex

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

const (
	defaultRexBin      = "rex"
	defaultTermcastBin = "termcast-browser"
	defaultSplitRatio  = 50
	terminalCreator    = "com.superlogical.terminal"
	sshValueOptions    = "BbcDEeFIiJLlmOopQRSWw"
)

type SplitSpec struct {
	SessionID   string
	BlockID     string
	Host        string
	Ratio       int
	TermcastBin string
	Label       string
	Focus       *bool
	AttachArgs  []string
}

type Config struct {
	RexBin      string
	TermcastBin string
	SessionID   string
	BlockID     string
	Host        string
	Ratio       int
	Label       string
	Focus       *bool
	AttachArgs  []string
	Env         []string
	ReadCmdline func(pid int) ([]string, error)
}

type paneTarget struct {
	sessionID string
	blockID   string
}

type OpenResult struct {
	BlockID   string
	Host      string
	SplitArgs []string
}

type blockListResponse struct {
	Blocks []blockInfo `json:"blocks"`
}

type blockInfo struct {
	BlockID     string `json:"block_id"`
	CreatorName string `json:"creator_name"`
	Placement   string `json:"placement"`
	HostID      string `json:"host_id"`
}

type processCallResponse struct {
	Child      *processInfo  `json:"child"`
	Foreground *processInfo  `json:"foreground"`
	Ancestors  []processInfo `json:"ancestors"`
}

type processInfo struct {
	PID         int    `json:"pid"`
	Name        string `json:"name"`
	Path        string `json:"path"`
	InvokedPath string `json:"invoked_path"`
	Argv0       string `json:"argv0"`
}

type hostsResponse struct {
	Hosts []hostEntry `json:"hosts"`
}

type hostEntry struct {
	Host hostDetail `json:"host"`
}

type hostDetail struct {
	Label     string   `json:"label"`
	HostID    string   `json:"host_id"`
	Endpoints []string `json:"endpoints"`
}

func BuildSplitArgs(spec SplitSpec) ([]string, error) {
	if strings.TrimSpace(spec.BlockID) == "" {
		return nil, errors.New("rex: block ID is required")
	}
	if strings.TrimSpace(spec.Host) == "" {
		return nil, errors.New("rex: SSH host is required")
	}

	ratio := spec.Ratio
	if ratio == 0 {
		ratio = defaultSplitRatio
	}
	if ratio < 1 || ratio > 99 {
		return nil, fmt.Errorf("rex: split ratio %d must be between 1 and 99", ratio)
	}

	termcastBin := cmp.Or(spec.TermcastBin, defaultTermcastBin)
	label := cmp.Or(spec.Label, "browser:"+spec.Host)

	args := []string{"split"}
	if sessionID := strings.TrimSpace(spec.SessionID); sessionID != "" {
		args = append(args, "--session", sessionID)
	}
	args = append(args,
		"--block", spec.BlockID,
		"--split", "right",
		"--ratio", strconv.Itoa(ratio),
		"--label", label,
	)
	if spec.Focus != nil && !*spec.Focus {
		args = append(args, "--focus=false")
	}
	args = append(args, "--", termcastBin, "attach")
	args = append(args, spec.AttachArgs...)
	args = append(args, spec.Host)
	return args, nil
}

func Open(ctx context.Context, cfg Config) (OpenResult, error) {
	env := cfg.Env
	if env == nil {
		env = os.Environ()
	}

	target, err := resolveTarget(ctx, cfg, env)
	if err != nil {
		return OpenResult{}, err
	}

	host, err := resolveHost(ctx, cfg, target)
	if err != nil {
		return OpenResult{}, err
	}

	splitArgs, err := BuildSplitArgs(SplitSpec{
		SessionID:   target.sessionID,
		BlockID:     target.blockID,
		Host:        host,
		Ratio:       cfg.Ratio,
		TermcastBin: cfg.TermcastBin,
		Label:       cfg.Label,
		Focus:       cfg.Focus,
		AttachArgs:  cfg.AttachArgs,
	})
	if err != nil {
		return OpenResult{}, err
	}

	if _, err := runRex(ctx, cfg.RexBin, splitArgs); err != nil {
		return OpenResult{}, fmt.Errorf("rex: open right split for %s: %w", host, err)
	}

	return OpenResult{
		BlockID:   target.blockID,
		Host:      host,
		SplitArgs: splitArgs,
	}, nil
}

func resolveTarget(ctx context.Context, cfg Config, env []string) (paneTarget, error) {
	sessionID := cmp.Or(strings.TrimSpace(cfg.SessionID), strings.TrimSpace(lookupEnv(env, "REX_SESSION")))
	if id := strings.TrimSpace(cfg.BlockID); id != "" {
		return paneTarget{sessionID: sessionID, blockID: id}, nil
	}
	if id := strings.TrimSpace(lookupEnv(env, "REX_BLOCK")); id != "" {
		return paneTarget{sessionID: sessionID, blockID: id}, nil
	}
	if lookupEnv(env, "TERM_PROGRAM") != "rex" {
		return paneTarget{}, errors.New("rex: not inside a Rex terminal (set REX_BLOCK or run from a Rex pane)")
	}

	blocks, err := listBlocks(ctx, cfg.RexBin, sessionID)
	if err != nil {
		return paneTarget{}, err
	}
	for _, block := range blocks {
		if block.CreatorName == terminalCreator && block.Placement == "placed" && block.BlockID != "" {
			return paneTarget{sessionID: sessionID, blockID: block.BlockID}, nil
		}
	}
	return paneTarget{}, errors.New("rex: no active Rex terminal pane found")
}

func resolveHost(ctx context.Context, cfg Config, target paneTarget) (string, error) {
	if host := strings.TrimSpace(cfg.Host); host != "" {
		return host, nil
	}
	if host, ok := resolveHostFromProcess(ctx, cfg, target); ok {
		return host, nil
	}
	if host, ok := resolveHostFromRemoteRex(ctx, cfg.RexBin, target); ok {
		return host, nil
	}
	return "", fmt.Errorf("rex: no active SSH host detected in pane %s; connect with `ssh <host>` first or pass an explicit host", target.blockID)
}

func resolveHostFromProcess(ctx context.Context, cfg Config, target paneTarget) (string, bool) {
	args := []string{"block", "call", "process"}
	if target.sessionID != "" {
		args = append(args, "--session", target.sessionID)
	}
	args = append(args, "--block", target.blockID)

	out, err := runRex(ctx, cfg.RexBin, args)
	if err != nil {
		return "", false
	}

	var proc processCallResponse
	if err := json.Unmarshal(out, &proc); err != nil {
		return "", false
	}

	readCmdline := cfg.ReadCmdline
	if readCmdline == nil {
		readCmdline = readProcessCmdline
	}
	for _, candidate := range collectProcessCandidates(proc) {
		if !looksLikeSSHProcess(candidate) || candidate.PID <= 0 {
			continue
		}
		argv, err := readCmdline(candidate.PID)
		if err != nil {
			continue
		}
		if host, ok := ParseSSHArgv(argv); ok {
			return host, true
		}
	}
	return "", false
}

func resolveHostFromRemoteRex(ctx context.Context, rexBin string, target paneTarget) (string, bool) {
	blocks, err := listBlocks(ctx, rexBin, target.sessionID)
	if err != nil {
		return "", false
	}

	var hostID string
	for _, block := range blocks {
		if block.BlockID == target.blockID {
			hostID = block.HostID
			break
		}
	}
	if hostID == "" {
		return "", false
	}

	out, err := runRex(ctx, rexBin, []string{"hosts", "--json"})
	if err != nil {
		return "", false
	}

	var hosts hostsResponse
	if err := json.Unmarshal(out, &hosts); err != nil {
		return "", false
	}

	for _, entry := range hosts.Hosts {
		if entry.Host.HostID != hostID {
			continue
		}
		if host := endpointToSSHHost(entry.Host); host != "" {
			return host, true
		}
	}
	return "", false
}

func endpointToSSHHost(detail hostDetail) string {
	for _, ep := range detail.Endpoints {
		if !strings.HasPrefix(ep, "ssh://") {
			continue
		}
		if host := normalizeSSHDestination(ep, ""); host != "" {
			return host
		}
	}
	return strings.TrimSpace(detail.Label)
}

func collectProcessCandidates(proc processCallResponse) []processInfo {
	candidates := make([]processInfo, 0, len(proc.Ancestors)+2)
	if proc.Foreground != nil {
		candidates = append(candidates, *proc.Foreground)
	}
	candidates = append(candidates, proc.Ancestors...)
	if proc.Child != nil {
		candidates = append(candidates, *proc.Child)
	}
	return candidates
}

func looksLikeSSHProcess(p processInfo) bool {
	return isSSHBinary(p.Name) ||
		isSSHBinary(p.Path) ||
		isSSHBinary(p.InvokedPath) ||
		isSSHBinary(p.Argv0)
}

func listBlocks(ctx context.Context, rexBin, sessionID string) ([]blockInfo, error) {
	args := []string{"block", "ls"}
	if sessionID != "" {
		args = append(args, "--session", sessionID)
	}
	args = append(args, "--json")

	out, err := runRex(ctx, rexBin, args)
	if err != nil {
		return nil, fmt.Errorf("rex: list blocks: %w", err)
	}

	var resp blockListResponse
	if err := json.Unmarshal(out, &resp); err != nil {
		return nil, fmt.Errorf("rex: decode block list: %w", err)
	}
	return resp.Blocks, nil
}

func runRex(ctx context.Context, rexBin string, args []string) ([]byte, error) {
	bin := cmp.Or(rexBin, defaultRexBin)
	cmd := exec.CommandContext(ctx, bin, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("%s %s: %s", bin, strings.Join(args, " "), msg)
		}
		return nil, err
	}
	return out, nil
}

func readProcessCmdline(pid int) ([]string, error) {
	procPath := fmt.Sprintf("/proc/%d/cmdline", pid)
	if raw, err := os.ReadFile(procPath); err == nil && len(raw) > 0 {
		return splitNulArgs(raw), nil
	}

	out, err := exec.Command("ps", "-o", "args=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return nil, err
	}
	return splitShellArgs(string(out)), nil
}

func lookupEnv(env []string, key string) string {
	prefix := key + "="
	for _, entry := range env {
		if val, ok := strings.CutPrefix(entry, prefix); ok {
			return val
		}
	}
	return ""
}

func ParseSSHArgv(argv []string) (string, bool) {
	if len(argv) < 2 || !isSSHBinary(argv[0]) {
		return "", false
	}

	var loginUser string
	var dest string
	for i := 1; i < len(argv); i++ {
		arg := argv[i]
		if arg == "--" {
			if i+1 < len(argv) {
				dest = argv[i+1]
			}
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			dest = arg
			break
		}
		opt := parseSSHFlagCluster(arg[1:], argv, i)
		if opt.loginUser != "" {
			loginUser = opt.loginUser
		}
		if opt.consumedNext {
			i++
		}
	}

	dest = normalizeSSHDestination(dest, loginUser)
	if dest == "" {
		return "", false
	}
	return dest, true
}

func ParseSSHCmdline(raw []byte) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	if bytes.IndexByte(raw, 0) >= 0 {
		return ParseSSHArgv(splitNulArgs(raw))
	}
	return ParseSSHArgv(splitShellArgs(string(raw)))
}

type sshFlagParse struct {
	loginUser    string
	consumedNext bool
}

func parseSSHFlagCluster(flags string, argv []string, idx int) sshFlagParse {
	for pos := range len(flags) {
		ch := flags[pos]
		if strings.IndexByte(sshValueOptions, ch) < 0 {
			continue
		}
		rest := flags[pos+1:]
		if rest != "" {
			if ch == 'l' {
				return sshFlagParse{loginUser: rest}
			}
			return sshFlagParse{}
		}
		if idx+1 >= len(argv) {
			return sshFlagParse{}
		}
		if ch == 'l' {
			return sshFlagParse{loginUser: argv[idx+1], consumedNext: true}
		}
		return sshFlagParse{consumedNext: true}
	}
	return sshFlagParse{}
}

func isSSHBinary(arg0 string) bool {
	base := arg0
	if _, after, ok := strings.CutLast(base, "/"); ok {
		base = after
	}
	if _, after, ok := strings.CutLast(base, `\`); ok {
		base = after
	}
	base = strings.TrimPrefix(base, "-")
	return base == "ssh" || base == "ssh.exe"
}

func normalizeSSHDestination(dest, loginUser string) string {
	dest = strings.TrimSpace(dest)
	if dest == "" {
		return ""
	}
	if after, ok := strings.CutPrefix(dest, "ssh://"); ok {
		trimmed := strings.TrimSuffix(after, "/")
		if trimmed != "" && !strings.ContainsAny(trimmed, ":/") {
			return trimmed
		}
		return dest
	}
	if loginUser != "" && !strings.Contains(dest, "@") {
		return loginUser + "@" + dest
	}
	return dest
}

func splitNulArgs(raw []byte) []string {
	parts := bytes.Split(raw, []byte{0})
	argv := make([]string, 0, len(parts))
	for _, part := range parts {
		if len(part) == 0 {
			continue
		}
		argv = append(argv, string(part))
	}
	return argv
}

func splitShellArgs(line string) []string {
	var argv []string
	var cur strings.Builder
	var quote byte
	escaped := false

	for i := range len(line) {
		ch := line[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			continue
		}
		if quote == '\'' {
			if ch == '\'' {
				quote = 0
				continue
			}
			cur.WriteByte(ch)
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if quote == '"' {
			if ch == '"' {
				quote = 0
				continue
			}
			cur.WriteByte(ch)
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
			continue
		}
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' {
			if cur.Len() > 0 {
				argv = append(argv, cur.String())
				cur.Reset()
			}
			continue
		}
		cur.WriteByte(ch)
	}
	if cur.Len() > 0 {
		argv = append(argv, cur.String())
	}
	return argv
}
