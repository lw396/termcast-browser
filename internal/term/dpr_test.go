//go:build unix

package term_test

import (
	"testing"

	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/term"
)

func TestParseDPR(t *testing.T) {
	valid := []struct {
		raw  string
		want float64
	}{
		{raw: "", want: 0},
		{raw: "auto", want: 0},
		{raw: "AUTO", want: 0},
		{raw: " 1 ", want: 1},
		{raw: "1.5", want: 1.5},
		{raw: "2", want: 2},
		{raw: "0.5", want: 0.5},
		{raw: "4", want: 4},
	}
	for _, tc := range valid {
		got, err := term.ParseDPR(tc.raw)
		if err != nil {
			t.Fatalf("ParseDPR(%q) error = %v, want %v", tc.raw, err, tc.want)
		}
		if got != tc.want {
			t.Fatalf("ParseDPR(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}

	invalid := []string{"0", "-1", "0.25", "4.5", "NaN", "Inf", "+Inf", "abc"}
	for _, raw := range invalid {
		if got, err := term.ParseDPR(raw); err == nil {
			t.Fatalf("ParseDPR(%q) = %v, want error", raw, got)
		}
	}
}

func TestInferDPRFromWinSize(t *testing.T) {
	cases := []struct {
		name string
		ws   term.WinSize
		want float64
	}{
		{name: "zero winsize", ws: term.WinSize{}, want: 1},
		{name: "cells only no pixels", ws: term.WinSize{Cols: 80, Rows: 24}, want: 1},
		{name: "standard 1x 10x20 cells", ws: term.WinSize{Cols: 80, Rows: 24, WidthPx: 800, HeightPx: 480}, want: 1},
		{name: "standard 1x large 12x22.5 cells", ws: term.WinSize{Cols: 120, Rows: 40, WidthPx: 1440, HeightPx: 900}, want: 1},
		{name: "retina 2x 20x40 cells", ws: term.WinSize{Cols: 80, Rows: 24, WidthPx: 1600, HeightPx: 960}, want: 2},
		{name: "retina 2x 16x32 cells", ws: term.WinSize{Cols: 100, Rows: 30, WidthPx: 1600, HeightPx: 960}, want: 2},
		{name: "retina 2x narrow font 12x32 cells", ws: term.WinSize{Cols: 100, Rows: 30, WidthPx: 1200, HeightPx: 960}, want: 2},
		{name: "retina 3x 24x48 cells", ws: term.WinSize{Cols: 80, Rows: 24, WidthPx: 1920, HeightPx: 1152}, want: 3},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := term.InferDPR(tc.ws); got != tc.want {
				t.Fatalf("InferDPR(%+v) = %v, want %v", tc.ws, got, tc.want)
			}
		})
	}
}

func TestCanvasPhysicalSizeAndViewportWithDPR(t *testing.T) {
	ws1x := term.WinSize{Cols: 80, Rows: 24, WidthPx: 800, HeightPx: 480}
	physW, physH := ws1x.CanvasPhysicalSize(term.TopBarRows)
	if physW != 800 || physH != 440 {
		t.Fatalf("CanvasPhysicalSize(1x) = (%d, %d), want (800, 440)", physW, physH)
	}

	vpOverride := ws1x.CanvasViewportWithDPR(term.TopBarRows, 2)
	wantOverride := protocol.Viewport{Width: 400, Height: 220, DeviceScaleFactor: 2}
	if vpOverride != wantOverride {
		t.Fatalf("CanvasViewportWithDPR(dpr=2) = %+v, want %+v", vpOverride, wantOverride)
	}

	ws2x := term.WinSize{Cols: 80, Rows: 24, WidthPx: 1600, HeightPx: 960}
	physW2, physH2 := ws2x.CanvasPhysicalSize(term.TopBarRows)
	if physW2 != 1600 || physH2 != 880 {
		t.Fatalf("CanvasPhysicalSize(2x) = (%d, %d), want (1600, 880)", physW2, physH2)
	}
	vpAuto := ws2x.CanvasViewport(term.TopBarRows)
	wantAuto := protocol.Viewport{Width: 800, Height: 440, DeviceScaleFactor: 2}
	if vpAuto != wantAuto {
		t.Fatalf("CanvasViewport(2x auto) = %+v, want %+v", vpAuto, wantAuto)
	}
}
