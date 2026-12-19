//go:build !linux

package term

import (
	"context"
	"errors"
	"io"
	"os"
	"syscall"
	"time"
)

func enterProbeTTY(_ *os.File) func() {
	return func() {}
}

func readNonblockFile(ctx context.Context, f *os.File, deadline time.Time, buf []byte) (int, error) {
	rawConn, err := f.SyscallConn()
	if err != nil {
		return 0, err
	}

	var setErr error
	if err := rawConn.Control(func(fd uintptr) {
		setErr = syscall.SetNonblock(int(fd), true)
	}); err != nil {
		return 0, err
	}
	if setErr != nil {
		return 0, setErr
	}
	defer func() {
		_ = rawConn.Control(func(fd uintptr) {
			_ = syscall.SetNonblock(int(fd), false)
		})
	}()

	for {
		var n int
		var readErr error
		if err := rawConn.Control(func(fd uintptr) {
			n, readErr = syscall.Read(int(fd), buf)
		}); err != nil {
			return 0, err
		}
		if n > 0 {
			return n, nil
		}
		if readErr == nil {
			return 0, io.EOF
		}
		if errors.Is(readErr, syscall.EINTR) {
			continue
		}
		if !errors.Is(readErr, syscall.EAGAIN) && !errors.Is(readErr, syscall.EWOULDBLOCK) {
			return 0, readErr
		}
		if err := waitProbePollTick(ctx, deadline); err != nil {
			return 0, err
		}
	}
}
