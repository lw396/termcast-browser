//go:build linux

package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

type ControllableSSHShim struct {
	BinPath  string
	PIDLog   string
	ExitLog  string
	FailFlag string
}

func WriteControllableSSHShim(t *testing.T, dir string) ControllableSSHShim {
	t.Helper()
	pidLog := filepath.Join(dir, "ssh-pids.log")
	exitLog := filepath.Join(dir, "ssh-exits.log")
	failFlag := filepath.Join(dir, "ssh-fail.flag")
	binPath := filepath.Join(dir, "ssh-ctrl-shim.sh")

	script := fmt.Sprintf(`#!/bin/sh
while [ "$#" -gt 0 ]; do
  if [ "$1" = "--" ]; then
    shift
    break
  fi
  shift
done
shift
case "$*" in
  *" connect"*)
    if [ -f %q ]; then
      exit 1
    fi
    /bin/sh -c "echo \$\$ >> %q; exec $*"
    status=$?
    echo "$status" >> %q
    exit "$status"
    ;;
  *)
    exec /bin/sh -c "exec $*"
    ;;
esac
`, failFlag, pidLog, exitLog)

	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write controllable ssh shim: %v", err)
	}
	return ControllableSSHShim{
		BinPath:  binPath,
		PIDLog:   pidLog,
		ExitLog:  exitLog,
		FailFlag: failFlag,
	}
}

func (s ControllableSSHShim) SetFail(fail bool) error {
	if fail {
		return os.WriteFile(s.FailFlag, []byte("1"), 0o600)
	}
	err := os.Remove(s.FailFlag)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func (s ControllableSSHShim) PIDs() []int {
	raw, err := os.ReadFile(s.PIDLog)
	if err != nil {
		return nil
	}
	var pids []int
	for line := range strings.SplitSeq(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if pid, err := strconv.Atoi(line); err == nil && pid > 0 {
			pids = append(pids, pid)
		}
	}
	return pids
}

func (s ControllableSSHShim) ExitCount() int {
	raw, err := os.ReadFile(s.ExitLog)
	if err != nil {
		return 0
	}
	count := 0
	for line := range strings.SplitSeq(string(raw), "\n") {
		if strings.TrimSpace(line) != "" {
			count++
		}
	}
	return count
}

func (s ControllableSSHShim) WaitForInvocationCount(t *testing.T, want int, timeout time.Duration) {
	t.Helper()
	if !waitUntil(timeout, func() bool { return len(s.PIDs()) >= want }) {
		t.Fatalf("SSH shim invocations = %d, want >= %d within %s", len(s.PIDs()), want, timeout)
	}
}

func (s ControllableSSHShim) WaitForExitCount(t *testing.T, want int, timeout time.Duration) {
	t.Helper()
	if !waitUntil(timeout, func() bool { return s.ExitCount() >= want }) {
		t.Fatalf("SSH shim exits = %d, want >= %d within %s", s.ExitCount(), want, timeout)
	}
}

func (s ControllableSSHShim) KillLatest(t *testing.T) {
	t.Helper()
	pids := s.PIDs()
	if len(pids) == 0 {
		t.Fatal("no SSH shim PID recorded to kill")
	}
	pid := pids[len(pids)-1]
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL ssh shim pid %d: %v", pid, err)
	}
}
