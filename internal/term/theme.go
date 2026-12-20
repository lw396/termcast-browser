package term

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

type RGB struct {
	R uint8
	G uint8
	B uint8
}

func (c RGB) Mix(other RGB, t float64) RGB {
	t = max(0, min(1, t))
	return RGB{
		R: mixChannel(c.R, other.R, t),
		G: mixChannel(c.G, other.G, t),
		B: mixChannel(c.B, other.B, t),
	}
}

func (c RGB) isLight() bool {
	lum := 0.2126*float64(c.R) + 0.7152*float64(c.G) + 0.0722*float64(c.B)
	return lum > 128
}

func mixChannel(a, b uint8, t float64) uint8 {
	v := math.Round(float64(a) + (float64(b)-float64(a))*t)
	return uint8(max(0, min(255, v)))
}

type TerminalColors struct {
	FG    RGB
	HasFG bool
	BG    RGB
	HasBG bool
}

type Theme struct {
	HasTerminalBG bool
	BG            RGB
	FG            RGB
	Muted         RGB
	Subtle        RGB
	SurfaceActive RGB
	FieldBG       RGB
	SelectionBG   RGB
	Accent        RGB
	Green         RGB
	GreenBG       RGB
	Red           RGB
	RedBG         RGB
}

var (
	fallbackDarkBG  = RGB{R: 30, G: 32, B: 38}
	fallbackDarkFG  = RGB{R: 230, G: 233, B: 239}
	fallbackLightFG = RGB{R: 31, G: 35, B: 40}

	lightAccent = RGB{R: 26, G: 115, B: 232}
	lightGreen  = RGB{R: 24, G: 128, B: 56}
	lightRed    = RGB{R: 217, G: 48, B: 37}

	darkAccent = RGB{R: 110, G: 168, B: 254}
	darkGreen  = RGB{R: 76, G: 217, B: 139}
	darkRed    = RGB{R: 242, G: 109, B: 109}
)

func DefaultTheme() Theme {
	return NewTheme(TerminalColors{})
}

type resolvedColors struct {
	bg        RGB
	fg        RGB
	hasTermBG bool
}

func NewTheme(colors TerminalColors) Theme {
	base := resolveBaseColors(colors)
	if base.bg.isLight() {
		return buildLightTheme(base)
	}
	return buildDarkTheme(base)
}

func resolveBaseColors(colors TerminalColors) resolvedColors {
	if !colors.HasBG {
		return resolvedColors{bg: fallbackDarkBG, fg: fallbackDarkFG}
	}
	fg := colors.FG
	if !colors.HasFG {
		if colors.BG.isLight() {
			fg = fallbackLightFG
		} else {
			fg = fallbackDarkFG
		}
	}
	return resolvedColors{bg: colors.BG, fg: fg, hasTermBG: true}
}

func buildLightTheme(base resolvedColors) Theme {
	bg, fg := base.bg, base.fg
	return Theme{
		HasTerminalBG: base.hasTermBG,
		BG:            bg,
		FG:            fg,
		Muted:         fg.Mix(bg, 0.38),
		Subtle:        fg.Mix(bg, 0.68),
		SurfaceActive: bg.Mix(fg, 0.08),
		FieldBG:       bg.Mix(fg, 0.06),
		SelectionBG:   bg.Mix(lightAccent, 0.22),
		Accent:        lightAccent,
		Green:         lightGreen,
		GreenBG:       bg.Mix(lightGreen, 0.14),
		Red:           lightRed,
		RedBG:         bg.Mix(lightRed, 0.14),
	}
}

func buildDarkTheme(base resolvedColors) Theme {
	bg, fg := base.bg, base.fg
	return Theme{
		HasTerminalBG: base.hasTermBG,
		BG:            bg,
		FG:            fg,
		Muted:         fg.Mix(bg, 0.38),
		Subtle:        fg.Mix(bg, 0.66),
		SurfaceActive: bg.Mix(fg, 0.12),
		FieldBG:       bg.Mix(fg, 0.09),
		SelectionBG:   bg.Mix(darkAccent, 0.28),
		Accent:        darkAccent,
		Green:         darkGreen,
		GreenBG:       bg.Mix(darkGreen, 0.18),
		Red:           darkRed,
		RedBG:         bg.Mix(darkRed, 0.20),
	}
}

func (t Theme) BarStyle(fg RGB, bold bool) string {
	weight := "0"
	if bold {
		weight = "1"
	}
	if t.HasTerminalBG {
		return fmt.Sprintf("\x1b[%s;49;38;2;%d;%d;%dm", weight, fg.R, fg.G, fg.B)
	}
	return fmt.Sprintf("\x1b[%s;38;2;%d;%d;%d;48;2;%d;%d;%dm", weight, fg.R, fg.G, fg.B, t.BG.R, t.BG.G, t.BG.B)
}

func (t Theme) FillStyle(fg, bg RGB, bold bool) string {
	weight := "0"
	if bold {
		weight = "1"
	}
	return fmt.Sprintf("\x1b[%s;38;2;%d;%d;%d;48;2;%d;%d;%dm", weight, fg.R, fg.G, fg.B, bg.R, bg.G, bg.B)
}

func ParseOSCColor(payload string) (RGB, bool) {
	spec, ok := strings.CutPrefix(strings.TrimSpace(payload), "rgb:")
	if !ok {
		return RGB{}, false
	}
	rHex, rest, ok := strings.Cut(spec, "/")
	if !ok {
		return RGB{}, false
	}
	gHex, bHex, ok := strings.Cut(rest, "/")
	if !ok || strings.Contains(bHex, "/") {
		return RGB{}, false
	}
	r, okR := parseOSCChannel(rHex)
	g, okG := parseOSCChannel(gHex)
	b, okB := parseOSCChannel(bHex)
	if !okR || !okG || !okB {
		return RGB{}, false
	}
	return RGB{R: r, G: g, B: b}, true
}

func parseOSCChannel(hexStr string) (uint8, bool) {
	n := len(hexStr)
	if n < 1 || n > 4 {
		return 0, false
	}
	val, err := strconv.ParseUint(hexStr, 16, 16)
	if err != nil {
		return 0, false
	}
	maxVal := uint64((1 << (4 * n)) - 1)
	scaled := math.Round(float64(val) * 255.0 / float64(maxVal))
	return uint8(scaled), true
}
