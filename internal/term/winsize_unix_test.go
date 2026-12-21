//go:build unix

package term_test

import (
	"context"
	"math"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/term"
)

func TestGetWinSizeReadsPTYDimensionsAndRejectsNonTTY(t *testing.T) {
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Fatalf("pty.Open() error = %v", err)
	}
	t.Cleanup(func() {
		_ = tty.Close()
		_ = ptmx.Close()
	})

	want := pty.Winsize{Cols: 120, Rows: 40, X: 1440, Y: 900}
	if err := pty.Setsize(ptmx, &want); err != nil {
		t.Fatalf("pty.Setsize() error = %v", err)
	}

	got, err := term.GetWinSize(tty.Fd())
	if err != nil {
		t.Fatalf("GetWinSize() error = %v", err)
	}
	if got.Cols != 120 || got.Rows != 40 || got.WidthPx != 1440 || got.HeightPx != 900 {
		t.Fatalf("GetWinSize() = %+v, want {Cols:120 Rows:40 WidthPx:1440 HeightPx:900}", got)
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe() error = %v", err)
	}
	t.Cleanup(func() {
		_ = r.Close()
		_ = w.Close()
	})
	if _, err := term.GetWinSize(r.Fd()); err == nil {
		t.Fatal("GetWinSize(pipe) succeeded, want error")
	}
}

func TestWatchResizeEmitsUpdatedWinSizeOnSIGWINCH(t *testing.T) {
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Fatalf("pty.Open() error = %v", err)
	}
	t.Cleanup(func() { _ = tty.Close(); _ = ptmx.Close() })

	if err := pty.Setsize(ptmx, &pty.Winsize{Cols: 80, Rows: 24, X: 800, Y: 480}); err != nil {
		t.Fatalf("pty.Setsize(initial) error = %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	ch, err := term.WatchResize(ctx, tty.Fd())
	if err != nil {
		t.Fatalf("WatchResize() error = %v", err)
	}

	if err := pty.Setsize(ptmx, &pty.Winsize{Cols: 60, Rows: 20, X: 600, Y: 400}); err != nil {
		t.Fatalf("pty.Setsize(updated) error = %v", err)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGWINCH); err != nil {
		t.Fatalf("Kill(SIGWINCH) error = %v", err)
	}

	select {
	case ws, ok := <-ch:
		if !ok || ws.Cols != 60 || ws.Rows != 20 || ws.WidthPx != 600 || ws.HeightPx != 400 {
			t.Fatalf("resize event = %+v (ok=%v), want 60x20 600x400", ws, ok)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for WatchResize event")
	}

	cancel()
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("expected WatchResize channel to close after cancel")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for WatchResize channel to close")
	}
}

func TestWinSizeCellAndCanvasViewport(t *testing.T) {
	ws := term.WinSize{Cols: 80, Rows: 24, WidthPx: 801, HeightPx: 481}
	cw, ch := ws.CellSizePx()
	if math.Abs(cw-801.0/80.0) > 1e-9 || math.Abs(ch-481.0/24.0) > 1e-9 {
		t.Fatalf("CellSizePx() = (%v, %v), want (%v, %v)", cw, ch, 801.0/80.0, 481.0/24.0)
	}
	vp := ws.CanvasViewport(term.TopBarRows)
	want := protocol.Viewport{Width: 800, Height: 440, DeviceScaleFactor: 1}
	if vp != want {
		t.Fatalf("CanvasViewport(px) = %+v, want %+v", vp, want)
	}

	cellOnly := term.WinSize{Cols: 81, Rows: 22}
	if got := cellOnly.CanvasViewport(term.TopBarRows); got != (protocol.Viewport{Width: 810, Height: 400, DeviceScaleFactor: 1}) {
		t.Fatalf("CanvasViewport(cells) = %+v, want 810x400", got)
	}

	if got := (term.WinSize{}).CanvasViewport(term.TopBarRows); got != (protocol.Viewport{}) {
		t.Fatalf("CanvasViewport(zero) = %+v, want zero", got)
	}
}
