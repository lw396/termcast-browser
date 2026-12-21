package term_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/lw396/termcast-browser/internal/term"
)

func TestSettingsModalRenderFeedbackAndThemeStyles(t *testing.T) {
	var out bytes.Buffer
	lightTheme := term.NewTheme(term.TerminalColors{
		BG:    term.RGB{R: 250, G: 250, B: 250},
		HasBG: true,
		FG:    term.RGB{R: 20, G: 20, B: 20},
		HasFG: true,
	})
	m := term.NewSettingsModal(&out)
	m.SetTheme(lightTheme)
	m.SetWinSize(term.WinSize{Cols: 80, Rows: 24})
	m.SetStatus(term.SettingsStatus{Transport: "LOCAL", Target: "local", Codec: "raw"})
	m.SetFeedback("Save failed", true)
	if err := m.Render(); err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	raw := out.String()
	if !strings.Contains(stripANSI(raw), "Save failed") {
		t.Fatalf("rendered modal missing error feedback: %s", stripANSI(raw))
	}

	out.Reset()
	m.ClearFeedback()
	if err := m.Render(); err != nil {
		t.Fatalf("Render(after ClearFeedback) error = %v", err)
	}
	if !strings.Contains(stripANSI(out.String()), "Esc / Ctrl+, Close") {
		t.Fatalf("rendered modal missing default footer after ClearFeedback: %s", stripANSI(out.String()))
	}
}
