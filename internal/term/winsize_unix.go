//go:build unix

package term

import (
	"context"
	"fmt"
	"math"
	"os"
	"os/signal"
	"syscall"

	"github.com/lw396/termcast-browser/internal/protocol"
	"golang.org/x/sys/unix"
)

const (
	defaultCellWidthPx  = 10
	defaultCellHeightPx = 20
)

type WinSize struct {
	Cols     int
	Rows     int
	WidthPx  int
	HeightPx int
}

func (ws WinSize) CellSizePx() (float64, float64) {
	if ws.Cols > 0 && ws.Rows > 0 && ws.WidthPx > 0 && ws.HeightPx > 0 {
		return float64(ws.WidthPx) / float64(ws.Cols), float64(ws.HeightPx) / float64(ws.Rows)
	}
	return float64(defaultCellWidthPx), float64(defaultCellHeightPx)
}

func (ws WinSize) CanvasPhysicalSize(topBarRows int) (int, int) {
	if ws.WidthPx > 0 && ws.HeightPx > 0 {
		h := ws.HeightPx
		if ws.Rows > topBarRows && topBarRows > 0 {
			barPx := (ws.HeightPx * topBarRows) / ws.Rows
			h = ws.HeightPx - barPx
		}
		return max(2, ws.WidthPx&^1), max(2, h&^1)
	}
	if ws.Cols > 0 && ws.Rows > 0 {
		canvasRows := max(1, ws.Rows-topBarRows)
		return max(2, (ws.Cols*defaultCellWidthPx)&^1), max(2, (canvasRows*defaultCellHeightPx)&^1)
	}
	return 0, 0
}

func (ws WinSize) CanvasCells(topBarRows int) (int, int) {
	if ws.Cols <= 0 || ws.Rows <= 0 {
		return 0, 0
	}
	return ws.Cols, max(1, ws.Rows-topBarRows)
}

func (ws WinSize) CanvasViewport(topBarRows int) protocol.Viewport {
	return ws.CanvasViewportWithDPR(topBarRows, 0)
}

func (ws WinSize) CanvasViewportWithDPR(topBarRows int, dprOverride float64) protocol.Viewport {
	physW, physH := ws.CanvasPhysicalSize(topBarRows)
	if physW <= 0 || physH <= 0 {
		return protocol.Viewport{}
	}
	dpr := ResolveDPR(ws, dprOverride)
	if dpr == 1 {
		return protocol.Viewport{
			Width:             physW,
			Height:            physH,
			DeviceScaleFactor: 1,
		}
	}
	return protocol.Viewport{
		Width:             max(2, int(math.Round(float64(physW)/dpr))),
		Height:            max(2, int(math.Round(float64(physH)/dpr))),
		DeviceScaleFactor: dpr,
	}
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
