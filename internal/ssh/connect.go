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
	closeWaitTimeout = 500 * time.Millisecond
	maxStderrCapture = 16 << 10
	DefaultRemoteBin = "termcast-browser"
	DefaultSSHBin    = "ssh"
)

type ConnectConfig struct {
	Host          string
	SSHBin        string
	RemoteBin     string
	SocketPath    string
	NoAutoInstall bool
	LiveStderr    io.Writer
}

type Pipe struct {
	stdout io.ReadCloser
	stdin  io.WriteCloser

	closeFn func() error
	stderr  *lockedBuffer
}

func (p *Pipe) Read(b []byte) (int, error) {
	return p.stdout.Read(b)
}

func (p *Pipe) Write(b []byte) (int, error) {
	return p.stdin.Write(b)
}

func (p *Pipe) CloseWrite() error {
	if p == nil || p.stdin == nil {
		return nil
	}
	return p.stdin.Close()
}

func (p *Pipe) Close() error {
	if p == nil || p.closeFn == nil {
		return nil
	}
	return p.closeFn()
}

func (p *Pipe) Stderr() string {
	if p == nil || p.stderr == nil {
		return ""
	}
	return p.stderr.String()
}

func (p *Pipe) StopLiveStderr() {
	if p == nil || p.stderr == nil {
		return
	}
	p.stderr.stopLive()
}

func BuildArgs(cfg ConnectConfig) ([]string, error) {
	if strings.TrimSpace(cfg.Host) == "" {
		return nil, errors.New("ssh: host is required")
	}

	remoteBin := cmp.Or(cfg.RemoteBin, DefaultRemoteBin)
	args := make([]string, 0, 9)
	args = append(args, "-T", "-e", "none", "--", cfg.Host, quoteRemoteArg(remoteBin), "connect")
	if cfg.SocketPath != "" {
		args = append(args, "--socket", quoteRemoteArg(cfg.SocketPath))
	}
	if cfg.NoAutoInstall {
		args = append(args, "--no-auto-install")
	}
	return args, nil
}

func Connect(ctx context.Context, cfg ConnectConfig) (*Pipe, error) {
	args, err := BuildArgs(cfg)
	if err != nil {
		return nil, err
	}

	sshBin := cmp.Or(cfg.SSHBin, DefaultSSHBin)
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

	stderr := &lockedBuffer{limit: maxStderrCapture, live: cfg.LiveStderr}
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
		stdout:  stdout,
		stdin:   stdin,
		closeFn: closeFn,
		stderr:  stderr,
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
		err := <-done
		_ = err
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
	live  io.Writer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.live != nil {
		_, _ = b.live.Write(p)
	}
	remaining := b.limit - b.buf.Len()
	if remaining > 0 {
		_, _ = b.buf.Write(p[:min(len(p), remaining)])
	}
	return len(p), nil
}

func (b *lockedBuffer) stopLive() {
	b.mu.Lock()
	b.live = nil
	b.mu.Unlock()
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
