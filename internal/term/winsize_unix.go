//go:build unix

package term

import "context"

type WinSize struct {
	Cols     int
	Rows     int
	WidthPx  int
	HeightPx int
}

func GetWinSize(_ uintptr) (WinSize, error) {
	return WinSize{}, ErrNotImplemented
}

func WatchResize(_ context.Context, _ uintptr) (<-chan WinSize, error) {
	return nil, ErrNotImplemented
}
