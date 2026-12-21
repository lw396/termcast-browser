package ssh

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"

	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/version"
)

var (
	ErrRemoteAutoInstallOff   = errors.New("ssh: remote auto-install is disabled (--no-auto-install)")
	ErrRemoteDevVersionNeeded = errors.New("ssh: local build is dev; pass --remote-version <tag> to install remote binary")
	ErrRemoteChecksumMismatch = errors.New("ssh: remote SHA256 checksum mismatch")
)

type SyncAction string

const (
	SyncActionNone      SyncAction = "none"
	SyncActionInstalled SyncAction = "installed"
	SyncActionUpgraded  SyncAction = "upgraded"
	SyncActionSkipped   SyncAction = "skipped"

	maxPromptBytes = 128
)

type SyncConfig struct {
	Host           string
	SSHBin         string
	RemoteBin      string
	LocalVersion   string
	RemoteVersion  string
	ReleaseBaseURL string
	AutoUpgrade    bool
	NoAutoInstall  bool
	PromptIn       io.Reader
	Progress       io.Writer
}

type SyncResult struct {
	RemoteBin     string
	Action        SyncAction
	RemoteVersion string
	Probe         RemoteProbe
}

type scriptResult struct {
	stdout string
	stderr string
}

type remoteInstallRequest struct {
	probe      RemoteProbe
	targetPath string
	targetVer  string
}

func ProbeRemote(ctx context.Context, cfg SyncConfig) (RemoteProbe, error) {
	if strings.TrimSpace(cfg.Host) == "" {
		return RemoteProbe{}, errors.New("ssh: host is required")
	}

	res, err := runRemoteScript(ctx, cfg, buildProbeScript(cfg.RemoteBin), nil)
	if err != nil {
		return RemoteProbe{}, formatRemoteErr("probe remote host "+cfg.Host, err, res.stderr)
	}
	probe, err := parseProbeOutput(res.stdout)
	if err != nil {
		return RemoteProbe{}, formatRemoteErr("probe remote host "+cfg.Host, err, res.stderr)
	}
	return probe, nil
}

func SyncRemoteBinary(ctx context.Context, cfg SyncConfig) (SyncResult, error) {
	if strings.TrimSpace(cfg.Host) == "" {
		return SyncResult{}, errors.New("ssh: host is required")
	}

	probe, err := ProbeRemote(ctx, cfg)
	if err != nil {
		return SyncResult{}, err
	}

	targetVer := resolveTargetVersion(cfg)
	if !probe.Exists {
		return syncMissingRemote(ctx, cfg, probe, targetVer)
	}
	return syncExistingRemote(ctx, cfg, probe, targetVer)
}

func resolveTargetVersion(cfg SyncConfig) string {
	if rv := strings.TrimSpace(cfg.RemoteVersion); rv != "" {
		return rv
	}
	lv := strings.TrimSpace(cfg.LocalVersion)
	if lv != "" && lv != version.DefaultVersion {
		return lv
	}
	return ""
}

func syncMissingRemote(ctx context.Context, cfg SyncConfig, probe RemoteProbe, targetVer string) (SyncResult, error) {
	if cfg.NoAutoInstall {
		return SyncResult{}, fmt.Errorf("%w: remote termcast-browser not found in PATH or ~/.local/bin/termcast-browser on %s", ErrRemoteAutoInstallOff, cfg.Host)
	}
	if targetVer == "" {
		return SyncResult{}, fmt.Errorf("%w (remote binary not found on %s)", ErrRemoteDevVersionNeeded, cfg.Host)
	}

	targetPath := cmp.Or(probe.BinaryPath, probe.DefaultBin)
	writeProgress(cfg.Progress, "Remote termcast-browser not found on %s; installing %s to %s...\n", cfg.Host, targetVer, targetPath)
	if err := installRemoteBinary(ctx, cfg, remoteInstallRequest{
		probe:      probe,
		targetPath: targetPath,
		targetVer:  targetVer,
	}); err != nil {
		return SyncResult{}, err
	}
	return SyncResult{
		RemoteBin:     targetPath,
		Action:        SyncActionInstalled,
		RemoteVersion: targetVer,
		Probe:         probe,
	}, nil
}

func syncExistingRemote(ctx context.Context, cfg SyncConfig, probe RemoteProbe, targetVer string) (SyncResult, error) {
	if targetVer == "" {
		if probe.Version != version.DefaultVersion {
			remoteVer := cmp.Or(probe.Version, "unknown")
			writeProgress(cfg.Progress, "Local build is dev (remote on %s is %s); skipping automatic remote sync. Pass --remote-version <tag> to replace the remote binary.\n", cfg.Host, remoteVer)
		}
		return SyncResult{
			RemoteBin:     probe.BinaryPath,
			Action:        SyncActionNone,
			RemoteVersion: probe.Version,
			Probe:         probe,
		}, nil
	}
	if probe.Version == targetVer {
		return SyncResult{
			RemoteBin:     probe.BinaryPath,
			Action:        SyncActionNone,
			RemoteVersion: probe.Version,
			Probe:         probe,
		}, nil
	}

	return syncMismatchedRemote(ctx, cfg, probe, targetVer)
}

func syncMismatchedRemote(ctx context.Context, cfg SyncConfig, probe RemoteProbe, targetVer string) (SyncResult, error) {
	remoteVer := cmp.Or(probe.Version, "unknown")
	writeProgress(cfg.Progress, "Remote termcast-browser version mismatch on %s: remote=%s, target=%s (%s)\n", cfg.Host, remoteVer, targetVer, probe.BinaryPath)

	if cfg.NoAutoInstall {
		writeProgress(cfg.Progress, "Skipping remote binary upgrade (--no-auto-install); continuing with protocol v%d compatibility.\n", protocol.Version)
		return SyncResult{
			RemoteBin:     probe.BinaryPath,
			Action:        SyncActionSkipped,
			RemoteVersion: probe.Version,
			Probe:         probe,
		}, nil
	}

	upgradeTarget := probe.BinaryPath
	if !probe.Writable && probe.DefaultBin != "" {
		upgradeTarget = probe.DefaultBin
	}

	if !cfg.AutoUpgrade {
		confirmed, err := confirmRemoteUpgrade(ctx, cfg, upgradeTarget, targetVer)
		if err != nil {
			return SyncResult{}, err
		}
		if !confirmed {
			writeProgress(cfg.Progress, "Keeping remote binary (%s); continuing with protocol v%d compatibility.\n", remoteVer, protocol.Version)
			return SyncResult{
				RemoteBin:     probe.BinaryPath,
				Action:        SyncActionSkipped,
				RemoteVersion: probe.Version,
				Probe:         probe,
			}, nil
		}
	}

	if err := installRemoteBinary(ctx, cfg, remoteInstallRequest{
		probe:      probe,
		targetPath: upgradeTarget,
		targetVer:  targetVer,
	}); err != nil {
		return SyncResult{}, err
	}

	writeProgress(cfg.Progress, "Updated on-disk binary at %s to %s. Any running Host Daemon was left untouched; restart it when convenient to use the new version. Continuing with protocol v%d compatibility.\n", upgradeTarget, targetVer, protocol.Version)
	return SyncResult{
		RemoteBin:     upgradeTarget,
		Action:        SyncActionUpgraded,
		RemoteVersion: targetVer,
		Probe:         probe,
	}, nil
}

func installRemoteBinary(ctx context.Context, cfg SyncConfig, req remoteInstallRequest) error {
	asset, err := ReleaseAssetName(cmp.Or(req.probe.OS, req.probe.RawOS), cmp.Or(req.probe.Arch, req.probe.RawArch))
	if err != nil {
		return err
	}
	baseURL := ResolveReleaseDownloadURL(cfg.ReleaseBaseURL, req.targetVer)
	script := buildInstallScript(installScriptParams{
		AssetName:    asset,
		ChecksumsURL: baseURL + "/checksums.txt",
		AssetURL:     baseURL + "/" + asset,
		TargetPath:   req.targetPath,
		Version:      req.targetVer,
	})

	res, err := runRemoteScript(ctx, cfg, script, cfg.Progress)
	if err == nil {
		return nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if strings.Contains(res.stderr, "SHA256 checksum mismatch") {
		return fmt.Errorf("%w: %s", ErrRemoteChecksumMismatch, strings.TrimSpace(res.stderr))
	}
	return formatRemoteErr("install remote binary on "+cfg.Host, err, res.stderr)
}

func confirmRemoteUpgrade(ctx context.Context, cfg SyncConfig, targetPath, targetVer string) (bool, error) {
	if cfg.PromptIn == nil {
		return false, nil
	}
	writeProgress(cfg.Progress, "Replace on-disk binary at %s with %s (running Host Daemon will NOT be restarted)? [y/N]: ", targetPath, targetVer)

	type readResult struct {
		line string
		err  error
	}
	ch := make(chan readResult, 1)
	go func() {
		line, err := readSingleLine(cfg.PromptIn)
		ch <- readResult{line: line, err: err}
	}()

	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case res := <-ch:
		if res.err != nil && !errors.Is(res.err, io.EOF) {
			return false, fmt.Errorf("ssh: read upgrade confirmation: %w", res.err)
		}
		answer := strings.ToLower(strings.TrimSpace(res.line))
		return answer == "y" || answer == "yes", nil
	}
}

func readSingleLine(r io.Reader) (string, error) {
	buf := make([]byte, 0, maxPromptBytes)
	var b [1]byte
	for len(buf) < maxPromptBytes {
		n, err := r.Read(b[:])
		if n > 0 {
			if b[0] == '\n' {
				return string(buf), nil
			}
			buf = append(buf, b[0])
		}
		if err != nil {
			return string(buf), err
		}
	}
	return string(buf), nil
}

func runRemoteScript(ctx context.Context, cfg SyncConfig, script string, liveStderr io.Writer) (scriptResult, error) {
	sshBin := cmp.Or(cfg.SSHBin, DefaultSSHBin)
	args := append(baseSSHArgs(cfg.Host), "/bin/sh", "-s")

	cmd := exec.CommandContext(ctx, sshBin, args...)
	cmd.Stdin = strings.NewReader(script)
	var stdout bytes.Buffer
	stderr := &lockedBuffer{limit: maxStderrCapture, live: liveStderr}
	cmd.Stdout = &stdout
	cmd.Stderr = stderr

	err := cmd.Run()
	return scriptResult{
		stdout: stdout.String(),
		stderr: stderr.String(),
	}, err
}

func formatRemoteErr(op string, err error, stderr string) error {
	if trimmed := strings.TrimSpace(stderr); trimmed != "" {
		return fmt.Errorf("ssh: %s failed: %w (ssh stderr: %s)", op, err, trimmed)
	}
	return fmt.Errorf("ssh: %s failed: %w", op, err)
}

func writeProgress(w io.Writer, format string, args ...any) {
	if w == nil {
		return
	}
	_, _ = fmt.Fprintf(w, format, args...)
}
