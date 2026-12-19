//go:build linux

package serve

import (
	"context"
	"net"
	"syscall"
	"time"
)

func killDaemonAtSocket(sockPath string) {
	conn, err := DialSocket(context.Background(), sockPath)
	if err != nil {
		return
	}
	defer conn.Close()

	if pid := peerPID(conn); pid > 0 {
		_ = syscall.Kill(pid, syscall.SIGTERM)
		waitPIDExit(pid)
	}
}

func waitPIDExit(pid int) {
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err != nil {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
}

func peerPID(conn net.Conn) int {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return 0
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return 0
	}
	var pid int
	_ = raw.Control(func(fd uintptr) {
		cred, err := syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
		if err == nil {
			pid = int(cred.Pid)
		}
	})
	return pid
}
