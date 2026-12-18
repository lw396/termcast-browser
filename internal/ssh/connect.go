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
	"sync"
	"time"
)

const (
	closeWaitTimeout  = 500 * time.Millisecond
	maxStderrCapture  = 16 << 10
	defaultRemoteBin  = "termcast-browser"
	defaultSSHBin     = "ssh"
)

var ErrNotImplemented = errors.New("ssh: not implemented")

type ConnectConfig struct {
	Host       string
	SSHBin     string
	RemoteBin  string
	SocketPath string
	ExtraArgs  []string
}

type Pipe struct {
	Stdout io.ReadCloser
	Stdin  io.WriteCloser
	Close  func() error

	stderr *lockedBuffer
}

func (p *Pipe) Stderr() string {
	if p == nil || p.stderr == nil {
		return ""
	}
	return p.stderr.String()
}

func BuildArgs(cfg ConnectConfig) ([]string, error) {
	if strings.TrimSpace(cfg.Host) == "" {
		return nil, errors.New("ssh: host is required")
	}

	remoteBin := cmp.Or(cfg.RemoteBin, defaultRemoteBin)
	args := make([]string, 0, 8+len(cfg.ExtraArgs))
	args = append(args, "-T", "-e", "none")
	args = append(args, cfg.ExtraArgs...)
	args = append(args, "--", cfg.Host, quoteRemoteArg(remoteBin), "connect")
	if cfg.SocketPath != "" {
		args = append(args, "--socket", quoteRemoteArg(cfg.SocketPath))
	}
	return args, nil
}

func Connect(ctx context.Context, cfg ConnectConfig) (*Pipe, error) {
	args, err := BuildArgs(cfg)
	if err != nil {
		return nil, err
	}

	sshBin := cmp.Or(cfg.SSHBin, defaultSSHBin)
	cmd := exec.CommandContext(ctx, sshBin, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("create ssh stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("create ssh stdout pipe: %w", err)
	}

	stderr := &lockedBuffer{limit: maxStderrCapture}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("start %s: %w", sshBin, err)
	}

	var closeOnce sync.Once
	closeFn := func() error {
		var closeErr error
		closeOnce.Do(func() {
			_ = stdin.Close()
			_ = stdout.Close()
			closeErr = waitOrKill(cmd, closeWaitTimeout)
		})
		return closeErr
	}

	return &Pipe{
		Stdout: stdout,
		Stdin:  stdin,
		Close:  closeFn,
		stderr: stderr,
	}, nil
}

func waitOrKill(cmd *exec.Cmd, timeout time.Duration) error {
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case err := <-done:
		return normalizeWaitErr(err)
	case <-timer.C:
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		<-done
		return nil
	}
}

func normalizeWaitErr(err error) error {
	if err == nil {
		return nil
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok && exitErr.ExitCode() == -1 {
		return nil
	}
	return err
}

func quoteRemoteArg(arg string) string {
	if isSafeRemoteToken(arg) {
		return arg
	}
	return "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
}

func isSafeRemoteToken(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '_', '.', '/', ':', '-':
			continue
		default:
			return false
		}
	}
	return true
}

type lockedBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	remaining := b.limit - b.buf.Len()
	if remaining > 0 {
		_, _ = b.buf.Write(p[:min(len(p), remaining)])
	}
	return len(p), nil
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
