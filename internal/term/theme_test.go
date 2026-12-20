package term_test

import (
	"strings"
	"testing"

	"github.com/lw396/termcast-browser/internal/term"
)

func TestParseOSCColorFormats(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  term.RGB
		ok    bool
	}{
		{name: "16-bit white", input: "rgb:ffff/ffff/ffff", want: term.RGB{R: 255, G: 255, B: 255}, ok: true},
		{name: "16-bit rex light bg", input: "rgb:f7f7/f8f8/fafa", want: term.RGB{R: 247, G: 248, B: 250}, ok: true},
		{name: "8-bit hex", input: "rgb:1e/20/26", want: term.RGB{R: 0x1e, G: 0x20, B: 0x26}, ok: true},
		{name: "12-bit hex", input: "rgb:fff/800/000", want: term.RGB{R: 255, G: 128, B: 0}, ok: true},
		{name: "4-bit hex", input: "rgb:f/0/8", want: term.RGB{R: 255, G: 0, B: 136}, ok: true},
		{name: "missing prefix", input: "ffff/ffff/ffff", ok: false},
		{name: "too few parts", input: "rgb:ff/ff", ok: false},
		{name: "too many parts", input: "rgb:ff/ff/ff/ff", ok: false},
		{name: "invalid hex", input: "rgb:zzzz/0000/0000", ok: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := term.ParseOSCColor(tc.input)
			if ok != tc.ok || (ok && got != tc.want) {
				t.Fatalf("ParseOSCColor(%q) = (%+v, %v), want (%+v, %v)", tc.input, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestNewThemeAdaptsToLightAndDarkTerminalColors(t *testing.T) {
	light := term.NewTheme(term.TerminalColors{
		BG:    term.RGB{R: 247, G: 248, B: 250},
		HasBG: true,
		FG:    term.RGB{R: 32, G: 33, B: 36},
		HasFG: true,
	})
	if !light.HasTerminalBG {
		t.Fatal("light.HasTerminalBG = false, want true")
	}
	if !strings.Contains(light.BarStyle(light.FG, false), ";49;") {
		t.Fatalf("light BarStyle should use terminal default bg (49): %q", light.BarStyle(light.FG, false))
	}
	if light.SurfaceActive.R >= light.BG.R {
		t.Fatalf("light SurfaceActive %+v should be slightly darker than light BG %+v", light.SurfaceActive, light.BG)
	}

	dark := term.NewTheme(term.TerminalColors{
		BG:    term.RGB{R: 24, G: 26, B: 32},
		HasBG: true,
		FG:    term.RGB{R: 235, G: 237, B: 242},
		HasFG: true,
	})
	if !dark.HasTerminalBG {
		t.Fatal("dark.HasTerminalBG = false, want true")
	}
	if dark.SurfaceActive.R <= dark.BG.R {
		t.Fatalf("dark SurfaceActive %+v should be slightly lighter than dark BG %+v", dark.SurfaceActive, dark.BG)
	}

	fallback := term.DefaultTheme()
	if fallback.HasTerminalBG {
		t.Fatal("DefaultTheme().HasTerminalBG = true, want false")
	}
	if !strings.Contains(fallback.BarStyle(fallback.FG, false), ";48;2;") {
		t.Fatalf("DefaultTheme BarStyle should emit explicit TrueColor bg: %q", fallback.BarStyle(fallback.FG, false))
	}
}
