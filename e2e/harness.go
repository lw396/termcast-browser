//go:build unix

package e2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
)

const (
	defaultPollInterval = 15 * time.Millisecond
	daemonStopTimeout   = 3 * time.Second
)

type CommandResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

type Harness struct {
	t          *testing.T
	BinaryPath string
	TempDir    string
	DataHome   string
	SocketPath string
	SSHShim    string
}

func BuildBinary(dir string) (string, error) {
	binPath := filepath.Join(dir, "termcast-browser")
	cmd := exec.Command("go", "build", "-o", binPath, "..")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("build termcast-browser binary: %w\n%s", err, string(out))
	}
	return binPath, nil
}

func NewHarness(t *testing.T, binaryPath string) *Harness {
	t.Helper()

	tempDir, err := os.MkdirTemp("", "tb-e2e-*")
	if err != nil {
		t.Fatalf("create e2e temp dir: %v", err)
	}
	t.Cleanup(func() {
		_ = os.RemoveAll(tempDir)
	})

	sockPath := filepath.Join(tempDir, "daemon.sock")
	shimPath, err := writeSSHShim(tempDir)
	if err != nil {
		t.Fatalf("write ssh shim: %v", err)
	}

	h := &Harness{
		t:          t,
		BinaryPath: binaryPath,
		TempDir:    tempDir,
		DataHome:   filepath.Join(tempDir, "xdg-data"),
		SocketPath: sockPath,
		SSHShim:    shimPath,
	}
	t.Cleanup(h.StopDaemon)
	return h
}

func (h *Harness) Env() []string {
	return append(os.Environ(),
		"XDG_DATA_HOME="+h.DataHome,
		"TERMCAST_CDP_ADDR=127.0.0.1:0",
	)
}

func (h *Harness) StartServe(extraArgs ...string) (*exec.Cmd, error) {
	args := []string{
		"serve",
		"--socket", h.SocketPath,
		"--user-data-dir", filepath.Join(h.TempDir, "profile"),
	}
	args = append(args, extraArgs...)

	cmd := exec.Command(h.BinaryPath, args...)
	cmd.Env = h.Env()
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start serve: %w", err)
	}
	return cmd, nil
}

func (h *Harness) StartServeReady(t *testing.T, ctx context.Context, extraArgs ...string) {
	t.Helper()
	serveCmd, err := h.StartServe(extraArgs...)
	if err != nil {
		t.Fatalf("StartServe() error = %v", err)
	}
	t.Cleanup(func() {
		h.StopDaemon()
		_ = serveCmd.Wait()
	})
	if err := h.WaitForSocket(ctx, 15*time.Second); err != nil {
		t.Fatalf("WaitForSocket() error = %v", err)
	}
}

func (h *Harness) RunCommand(ctx context.Context, args ...string) (CommandResult, error) {
	return runCommand(exec.CommandContext(ctx, h.BinaryPath, args...))
}

func runCommand(cmd *exec.Cmd) (CommandResult, error) {
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	res := CommandResult{
		Stdout: stdout.String(),
		Stderr: stderr.String(),
	}
	if err == nil {
		return res, nil
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		res.ExitCode = exitErr.ExitCode()
	}
	return res, err
}

func waitUntil(timeout time.Duration, pred func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if pred() {
			return true
		}
		time.Sleep(defaultPollInterval)
	}
	return false
}

func waitForCondition(t *testing.T, timeout time.Duration, check func() error) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if check() == nil {
			return
		}
		time.Sleep(defaultPollInterval)
	}
	if err := check(); err != nil {
		t.Fatal(err)
	}
}

func (h *Harness) StartAttach(ctx context.Context, size pty.Winsize, extraArgs ...string) (*PTYProcess, error) {
	args := []string{
		"attach",
		"--ssh-bin", h.SSHShim,
		"--remote-bin", h.BinaryPath,
		"--socket", h.SocketPath,
	}
	args = append(args, extraArgs...)
	args = append(args, "e2e-host")

	return StartPTY(ctx, PTYConfig{
		Command: h.BinaryPath,
		Args:    args,
		Env:     h.Env(),
		Size:    size,
	})
}

func (h *Harness) WaitForSocket(ctx context.Context, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		conn, err := net.DialTimeout("unix", h.SocketPath, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("socket %s not ready within %s: %w", h.SocketPath, timeout, err)
		}
		time.Sleep(defaultPollInterval)
	}
}

func (h *Harness) DaemonPID() int {
	out, err := exec.Command("ps", "-eo", "pid=,args=").Output()
	if err != nil {
		return 0
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		pid := matchDaemonLine(line, h.SocketPath)
		if pid > 0 {
			return pid
		}
	}
	return 0
}

func (h *Harness) StopDaemon() {
	pid := h.DaemonPID()
	if pid <= 0 {
		return
	}
	_ = syscall.Kill(pid, syscall.SIGTERM)

	deadline := time.Now().Add(daemonStopTimeout)
	for time.Now().Before(deadline) {
		if h.DaemonPID() == 0 {
			return
		}
		time.Sleep(defaultPollInterval)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
}

func matchDaemonLine(line, sockPath string) int {
	if !strings.Contains(line, "serve") || !strings.Contains(line, sockPath) {
		return 0
	}
	trimmed := strings.TrimSpace(line)
	pidField, _, ok := strings.Cut(trimmed, " ")
	if !ok {
		return 0
	}
	pid, err := strconv.Atoi(pidField)
	if err != nil {
		return 0
	}
	return pid
}

func writeSSHShim(dir string) (string, error) {
	path := filepath.Join(dir, "ssh-shim.sh")
	script := `#!/bin/sh
while [ "$#" -gt 0 ]; do
  if [ "$1" = "--" ]; then
    shift
    break
  fi
  shift
done
shift
exec /bin/sh -c "exec $*"
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		return "", err
	}
	return path, nil
}

func replaceEnvVars(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if ok {
			if _, replaced := overrides[k]; replaced {
				continue
			}
		}
		out = append(out, kv)
	}
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	return out
}
