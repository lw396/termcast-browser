package term_test

import (
	"bytes"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/term"
)

func TestSettingsModalRendersFullPipelineDiagnosticsAndFits24Rows(t *testing.T) {
	var out bytes.Buffer
	m := term.NewSettingsModal(&out)
	m.SetWinSize(term.WinSize{Cols: 80, Rows: 24})
	m.SetStatus(term.SettingsStatus{
		Transport:      "QUIC",
		Target:         "devbox",
		Codec:          "h264",
		Encoder:        "libx264",
		BitrateKbps:    2500,
		CanvasWidth:    800,
		CanvasHeight:   440,
		ViewportWidth:  800,
		ViewportHeight: 440,
		EffectiveDPR:   1,
		GraphicsMode:   term.GraphicsModeSHM,
		CDPProxyAddr:   "127.0.0.1:9222",
		ProfileDir:     "/tmp/profile",
		Workspace:      "User Space",
		Pipeline: term.PipelineDiagnostics{
			Host: &protocol.PipelineMetrics{
				FramesSent:    45,
				CaptureWaitMs: 3.2,
				EncodeMs:      1.8,
				SendMs:        0.4,
				QueueDepth:    1,
				QueueCapacity: 16,
				DroppedFrames: 2,
				ActiveMode:    "h264",
				CodecFrames:   map[string]uint64{"h264": 42, "png": 3},
			},
			FramesDecoded: 45,
			DecodeMs:      1.1,
			RenderMs:      0.7,
			HasDecode:     true,
			HasRender:     true,
			FPS:           24.5,
		},
	})
	m.SetItems([]term.SettingsItem{
		{ID: "zoom", Label: "Page Zoom", Value: "100%", Kind: term.SettingsItemStepper},
		{ID: "dpr", Label: "DPR", Value: "auto", Kind: term.SettingsItemStepper},
		{ID: "quality", Label: "Quality", Value: "balanced", Kind: term.SettingsItemStepper},
		{ID: "graphics_mode", Label: "Kitty Graphics", Value: "auto", Kind: term.SettingsItemStepper},
		{ID: "codec", Label: "Preferred Codec", Value: "auto", Kind: term.SettingsItemStepper},
		{ID: "quic", Label: "QUIC Acceleration", Value: "on", Kind: term.SettingsItemToggle},
		{ID: "reset", Label: "Reset to Defaults", Kind: term.SettingsItemAction},
	})

	if err := m.Render(); err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	plain := stripANSI(out.String())
	for _, want := range []string{
		"Pipeline",
		"cap 3.2ms · enc 1.8ms · send 0.4ms",
		"dec 1.1ms · ren 0.7ms",
		"24.5 fps",
		"1/16 · drop 2",
		"h264 (h264:42 png:3)",
		"Preferences",
		"Reset to Defaults",
		"Esc Close",
	} {
		if !strings.Contains(plain, want) {
			t.Fatalf("rendered modal missing %q:\n%s", want, plain)
		}
	}

	rows := parseCursorRows(out.String())
	if _, col := findTextCell(rows, "╰"); col == 0 {
		t.Fatalf("bottom border clipped at 80x24:\n%s", plain)
	}
	for row, line := range rows {
		if row <= term.TopBarRows || row > 24 {
			t.Fatalf("addressed invalid row %d", row)
		}
		if w := utf8.RuneCountInString(line); w > 80 {
			t.Fatalf("row %d rune width %d exceeds 80: %q", row, w, line)
		}
	}
}

func TestSettingsModalRendersViewerOnlyDiagnosticsForOlderDaemon(t *testing.T) {
	var out bytes.Buffer
	m := term.NewSettingsModal(&out)
	m.SetWinSize(term.WinSize{Cols: 80, Rows: 24})
	m.SetStatus(term.SettingsStatus{
		Transport: "SSH",
		Target:    "legacy-host",
		Codec:     "h264",
		Pipeline: term.PipelineDiagnostics{
			Host:          nil,
			FramesDecoded: 12,
			DecodeMs:      0.05,
			RenderMs:      1.3,
			HasDecode:     true,
			HasRender:     true,
			FPS:           12.0,
			ActiveMode:    "h264",
			CodecFrames:   map[string]uint64{"h264": 12},
		},
	})

	if err := m.Render(); err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	plain := stripANSI(out.String())
	for _, want := range []string{
		"Pipeline",
		"Host",
		"dec 0.05ms · ren 1.3ms",
		"12.0 fps",
		"h264 (h264:12)",
	} {
		if !strings.Contains(plain, want) {
			t.Fatalf("viewer-only modal missing %q:\n%s", want, plain)
		}
	}
}

func TestSettingsModalActiveModeTransitionsWithNonZeroCounts(t *testing.T) {
	counts := map[string]uint64{"h264": 42, "png": 3, "tile": 5}
	for _, tc := range []struct {
		mode string
		want string
	}{
		{mode: "h264", want: "h264 (h264:42 png:3 tile:5)"},
		{mode: "png", want: "png (h264:42 png:3 tile:5)"},
		{mode: "tile", want: "tile (h264:42 png:3 tile:5)"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			var out bytes.Buffer
			m := term.NewSettingsModal(&out)
			m.SetWinSize(term.WinSize{Cols: 80, Rows: 24})
			m.SetStatus(term.SettingsStatus{
				Transport: "QUIC",
				Codec:     "h264",
				Pipeline: term.PipelineDiagnostics{
					Host: &protocol.PipelineMetrics{
						FramesSent:  50,
						ActiveMode:  tc.mode,
						CodecFrames: counts,
					},
					FramesDecoded: 50,
					HasDecode:     true,
					FPS:           15.0,
				},
			})
			if err := m.Render(); err != nil {
				t.Fatalf("Render() error = %v", err)
			}
			plain := stripANSI(out.String())
			if !strings.Contains(plain, tc.want) {
				t.Fatalf("80-col modal missing %q:\n%s", tc.want, plain)
			}
			for row, line := range parseCursorRows(out.String()) {
				if w := utf8.RuneCountInString(line); w > 80 {
					t.Fatalf("row %d rune width %d exceeds 80: %q", row, w, line)
				}
			}
		})
	}
}
