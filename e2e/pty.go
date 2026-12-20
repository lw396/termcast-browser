//go:build unix

package e2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/creack/pty"
)

const ptyKillGrace = 2 * time.Second

type PTYConfig struct {
	Command string
	Args    []string
	Env     []string
	Size    pty.Winsize
}

type PTYProcess struct {
	cmd  *exec.Cmd
	file *os.File

	mu       sync.Mutex
	out      bytes.Buffer
	done     chan error
	readDone chan struct{}
	closed   bool
}

func StartPTY(ctx context.Context, cfg PTYConfig) (*PTYProcess, error) {
	if cfg.Command == "" {
		return nil, errors.New("e2e: pty command is required")
	}

	cmd := exec.CommandContext(ctx, cfg.Command, cfg.Args...)
	if len(cfg.Env) > 0 {
		cmd.Env = cfg.Env
	}

	size := normalizeWinsize(cfg.Size)
	ptmx, err := pty.StartWithSize(cmd, &size)
	if err != nil {
		return nil, fmt.Errorf("start pty for %s: %w", cfg.Command, err)
	}

	proc := &PTYProcess{
		cmd:      cmd,
		file:     ptmx,
		done:     make(chan error, 1),
		readDone: make(chan struct{}),
	}
	go proc.readOutput()
	go proc.waitProcess()
	return proc, nil
}

func (p *PTYProcess) Resize(size pty.Winsize) error {
	return pty.Setsize(p.file, &size)
}

func (p *PTYProcess) Size() (pty.Winsize, error) {
	ws, err := pty.GetsizeFull(p.file)
	if err != nil {
		return pty.Winsize{}, err
	}
	return *ws, nil
}

func (p *PTYProcess) Write(data []byte) (int, error) {
	return p.file.Write(data)
}

func (p *PTYProcess) Signal(sig os.Signal) error {
	if p.cmd.Process == nil {
		return nil
	}
	return p.cmd.Process.Signal(sig)
}

func (p *PTYProcess) PID() int {
	if p.cmd.Process == nil {
		return 0
	}
	return p.cmd.Process.Pid
}

func (p *PTYProcess) Output() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.out.String()
}

func (p *PTYProcess) Wait(ctx context.Context) error {
	var err error
	select {
	case err = <-p.done:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-p.readDone:
	case <-ctx.Done():
	}
	return err
}

func (p *PTYProcess) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	p.mu.Unlock()

	if p.cmd.Process != nil {
		_ = p.cmd.Process.Signal(os.Interrupt)
	}
	closeErr := p.file.Close()

	timer := time.NewTimer(ptyKillGrace)
	defer timer.Stop()

	select {
	case err := <-p.done:
		_ = err
		return closeErr
	case <-timer.C:
		if p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
		err := <-p.done
		_ = err
		return closeErr
	}
}

func (p *PTYProcess) readOutput() {
	defer close(p.readDone)
	buf := make([]byte, 4096)
	for {
		n, err := p.file.Read(buf)
		if n > 0 {
			p.mu.Lock()
			_, _ = p.out.Write(buf[:n])
			p.mu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

func (p *PTYProcess) waitProcess() {
	p.done <- p.cmd.Wait()
	close(p.done)
}

func normalizeWinsize(ws pty.Winsize) pty.Winsize {
	if ws.Cols == 0 {
		ws.Cols = 100
	}
	if ws.Rows == 0 {
		ws.Rows = 30
	}
	if ws.X == 0 {
		ws.X = 1000
	}
	if ws.Y == 0 {
		ws.Y = 600
	}
	return ws
}
