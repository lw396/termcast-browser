//go:build unix

package serve

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

func startDaemonDetached(cfg ConnectConfig) (*os.Process, error) {
	bin := cfg.DaemonBin
	if bin == "" {
		exe, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("resolve executable for host daemon: %w", err)
		}
		bin = exe
	}

	args := cfg.DaemonArgs
	if len(args) == 0 {
		args = []string{"serve", "--socket", cfg.SocketPath}
		if cfg.NoAutoInstall {
			args = append(args, "--no-auto-install")
		}
	}

	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", os.DevNull, err)
	}
	defer devNull.Close()

	cmd := exec.Command(bin, args...)
	cmd.Stdin = devNull
	cmd.Stdout = devNull
	cmd.Stderr = devNull
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start host daemon: %w", err)
	}
	return cmd.Process, nil
}

func pollDaemonExit(proc *os.Process) (bool, error) {
	var status syscall.WaitStatus
	wpid, err := syscall.Wait4(proc.Pid, &status, syscall.WNOHANG, nil)
	if err != nil || wpid == 0 {
		return false, nil
	}
	return true, fmt.Errorf("exit status %d", status.ExitStatus())
}
