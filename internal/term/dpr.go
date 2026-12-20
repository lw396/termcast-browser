//go:build unix

package term

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

const (
	minDPR = 0.5
	maxDPR = 4.0
)

func ParseDPR(raw string) (float64, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "auto") {
		return 0, nil
	}
	v, err := strconv.ParseFloat(trimmed, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < minDPR || v > maxDPR {
		return 0, fmt.Errorf("term: invalid dpr %q: expected \"auto\" or a number between %.1f and %.1f", raw, minDPR, maxDPR)
	}
	return v, nil
}

func InferDPR(ws WinSize) float64 {
	if ws.Cols <= 0 || ws.Rows <= 0 || ws.WidthPx <= 0 || ws.HeightPx <= 0 {
		return 1
	}
	cellW, cellH := ws.CellSizePx()
	if cellW >= 24 && cellH >= 48 {
		return 3
	}
	if cellH >= 32 || (cellW >= 15 && cellH >= 28) {
		return 2
	}
	return 1
}

func ResolveDPR(ws WinSize, override float64) float64 {
	if override > 0 {
		return override
	}
	return InferDPR(ws)
}
