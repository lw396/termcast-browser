//go:build unix

package term

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/sys/unix"
)

type WinSize struct {
	Cols     int
	Rows     int
	WidthPx  int
	HeightPx int
}

type resizeWatcher struct {
	fd    uintptr
	last  WinSize
	sigCh chan os.Signal
	out   chan WinSize
}

func GetWinSize(fd uintptr) (WinSize, error) {
	ws, err := unix.IoctlGetWinsize(int(fd), unix.TIOCGWINSZ)
	if err != nil {
		return WinSize{}, fmt.Errorf("term: get winsize: %w", err)
	}
	return WinSize{
		Cols:     int(ws.Col),
		Rows:     int(ws.Row),
		WidthPx:  int(ws.Xpixel),
		HeightPx: int(ws.Ypixel),
	}, nil
}

func WatchResize(ctx context.Context, fd uintptr) (<-chan WinSize, error) {
	initial, err := GetWinSize(fd)
	if err != nil {
		return nil, err
	}

	w := &resizeWatcher{
		fd:    fd,
		last:  initial,
		sigCh: make(chan os.Signal, 1),
		out:   make(chan WinSize, 1),
	}
	signal.Notify(w.sigCh, syscall.SIGWINCH)
	go w.run(ctx)
	return w.out, nil
}

func (w *resizeWatcher) run(ctx context.Context) {
	defer signal.Stop(w.sigCh)
	defer close(w.out)

	for {
		select {
		case <-ctx.Done():
			return
		case <-w.sigCh:
			ws, err := GetWinSize(w.fd)
			if err != nil || ws == w.last {
				continue
			}
			w.last = ws
			publishLatestWinSize(w.out, ws)
		}
	}
}

func publishLatestWinSize(out chan WinSize, ws WinSize) {
	select {
	case out <- ws:
		return
	default:
	}
	select {
	case <-out:
	default:
	}
	select {
	case out <- ws:
	default:
	}
}
