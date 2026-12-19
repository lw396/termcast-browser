//go:build linux

package attach_test

import (
	"context"
	"syscall"
	"time"

	"github.com/lw396/termcast-browser/internal/serve"
)

func killDaemonAtSocket(sockPath string) {
	conn, err := serve.DialSocket(context.Background(), sockPath)
	if err != nil {
		return
	}
	defer conn.Close()

	raw, ok := conn.(syscall.Conn)
	if !ok {
		return
	}
	sc, err := raw.SyscallConn()
	if err != nil {
		return
	}
	var pid int
	_ = sc.Control(func(fd uintptr) {
		cred, err := syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
		if err == nil {
			pid = int(cred.Pid)
		}
	})
	if pid > 0 {
		_ = syscall.Kill(pid, syscall.SIGTERM)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if err := syscall.Kill(pid, 0); err != nil {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}
