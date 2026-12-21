//go:build unix

package term

import (
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	xterm "golang.org/x/term"
)

const probePollSlice = 25 * time.Millisecond

func enterProbeTTY(f *os.File) func() {
	if f == nil {
		return func() {}
	}
	rawConn, err := f.SyscallConn()
	if err != nil {
		return func() {}
	}

	var saved *xterm.State
	_ = rawConn.Control(func(fd uintptr) {
		if !xterm.IsTerminal(int(fd)) {
			return
		}
		if st, err := xterm.MakeRaw(int(fd)); err == nil {
			saved = st
		}
	})
	if saved == nil {
		return func() {}
	}
	return sync.OnceFunc(func() {
		_ = rawConn.Control(func(fd uintptr) {
			_ = xterm.Restore(int(fd), saved)
		})
	})
}

func readNonblockFile(ctx context.Context, f *os.File, deadline time.Time, buf []byte) (int, error) {
	rawConn, err := f.SyscallConn()
	if err != nil {
		return 0, err
	}

	restore, err := setRawNonblock(rawConn)
	if err != nil {
		return 0, err
	}
	defer restore()

	return pollRawRead(ctx, rawConn, deadline, buf)
}

func setRawNonblock(rawConn syscall.RawConn) (func(), error) {
	var setErr error
	if err := rawConn.Control(func(fd uintptr) {
		setErr = syscall.SetNonblock(int(fd), true)
	}); err != nil {
		return nil, err
	}
	if setErr != nil {
		return nil, setErr
	}
	return func() {
		_ = rawConn.Control(func(fd uintptr) {
			_ = syscall.SetNonblock(int(fd), false)
		})
	}, nil
}

func pollRawRead(ctx context.Context, rawConn syscall.RawConn, deadline time.Time, buf []byte) (int, error) {
	for {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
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
		if err := waitFDReadable(ctx, rawConn, deadline); err != nil {
			return 0, err
		}
	}
}

func waitFDReadable(ctx context.Context, rawConn syscall.RawConn, deadline time.Time) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return errProbeTimeout
	}
	waitMs := max(int(min(remaining, probePollSlice).Milliseconds()), 1)

	var pollErr error
	if err := rawConn.Control(func(fd uintptr) {
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		_, pollErr = unix.Poll(fds, waitMs)
	}); err != nil {
		return err
	}
	if pollErr != nil && !errors.Is(pollErr, unix.EINTR) {
		return pollErr
	}
	return nil
}
