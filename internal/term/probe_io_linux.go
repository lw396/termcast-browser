//go:build linux

package term

import (
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

func enterProbeTTY(f *os.File) func() {
	if f == nil {
		return func() {}
	}
	rawConn, err := f.SyscallConn()
	if err != nil {
		return func() {}
	}

	var saved syscall.Termios
	modified := false
	_ = rawConn.Control(func(fd uintptr) {
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TCGETS, uintptr(unsafe.Pointer(&saved))); errno != 0 {
			return
		}
		if saved.Lflag&(syscall.ICANON|syscall.ECHO) == 0 {
			return
		}
		next := saved
		next.Lflag &^= syscall.ICANON | syscall.ECHO
		next.Cc[syscall.VMIN] = 1
		next.Cc[syscall.VTIME] = 0
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TCSETS, uintptr(unsafe.Pointer(&next))); errno == 0 {
			modified = true
		}
	})
	if !modified {
		return func() {}
	}
	return sync.OnceFunc(func() {
		_ = rawConn.Control(func(fd uintptr) {
			_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TCSETS, uintptr(unsafe.Pointer(&saved)))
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
