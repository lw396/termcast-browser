package term_test

import (
	"bytes"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/term"
)

func TestSettingsModalRendersCenteredStatusAndPlaceholders(t *testing.T) {
	var out bytes.Buffer
	m := term.NewSettingsModal(&out)
	m.SetTheme(term.DefaultTheme())
	m.SetWinSize(term.WinSize{Cols: 80, Rows: 24})
	m.SetStatus(term.SettingsStatus{
		Transport:      "LOCAL",
		Target:         "local",
		Codec:          "raw",
		CanvasWidth:    800,
		CanvasHeight:   440,
		ViewportWidth:  400,
		ViewportHeight: 220,
		EffectiveDPR:   2,
		GraphicsMode:   term.GraphicsModeSHM,
		Workspace:      "User Space",
	})

	if err := m.Render(); err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	raw := out.String()
	if !strings.HasPrefix(raw, "\x1b[?2026h") || !strings.HasSuffix(raw, "\x1b[?2026l") {
		t.Fatalf("Render() missing synchronized output wrapper: %q", raw)
	}
	if !strings.Contains(raw, "\x1b[?25l") {
		t.Fatalf("Render() missing hide cursor sequence")
	}
	for row := range parseCursorRows(raw) {
		if row <= term.TopBarRows {
			t.Fatalf("Render() addressed Top Bar row %d", row)
		}
	}

	plain := stripANSI(raw)
	for _, want := range []string{
		"Settings", "[×]", "LOCAL", "local", "raw", "uncompressed",
		"800×440", "400×220", "2x", "shm", "User Space", "—",
	} {
		if !strings.Contains(plain, want) {
			t.Fatalf("rendered modal missing %q:\n%s", want, plain)
		}
	}

	out.Reset()
	m.SetStatus(term.SettingsStatus{
		Transport:      "QUIC",
		Target:         "devbox",
		Codec:          "h264",
		Encoder:        "h264_videotoolbox",
		BitrateKbps:    2500,
		CanvasWidth:    1280,
		CanvasHeight:   720,
		ViewportWidth:  640,
		ViewportHeight: 360,
		EffectiveDPR:   2,
		GraphicsMode:   term.GraphicsModeFile,
		CDPProxyAddr:   "127.0.0.1:9222",
		ProfileDir:     "/home/u/.local/share/termcast-browser/profile",
		Workspace:      "Agent Space (research)",
	})
	if err := m.Render(); err != nil {
		t.Fatalf("second Render() error = %v", err)
	}
	plain2 := stripANSI(out.String())
	for _, want := range []string{
		"QUIC", "devbox", "h264", "h264_videotoolbox", "2500 kbps",
		"1280×720", "640×360", "file", "127.0.0.1:9222", "Agent Space",
	} {
		if !strings.Contains(plain2, want) {
			t.Fatalf("updated modal missing %q:\n%s", want, plain2)
		}
	}
}

func TestSettingsModalCloseByEscapeCloseButtonAndBackdropClick(t *testing.T) {
	var out bytes.Buffer
	m := term.NewSettingsModal(&out)
	m.SetWinSize(term.WinSize{Cols: 80, Rows: 24})
	m.SetStatus(term.SettingsStatus{Transport: "LOCAL", Target: "local", Codec: "raw"})
	if err := m.Render(); err != nil {
		t.Fatalf("Render() error = %v", err)
	}

	if act := m.HandleKey(protocol.KeyEvent{Action: protocol.KeyUp, Key: "Escape"}); act.Kind != term.SettingsActionNone {
		t.Fatalf("KeyUp Escape = %+v, want None", act)
	}
	if act := m.HandleKey(protocol.KeyEvent{Action: protocol.KeyDown, Key: "Escape"}); act.Kind != term.SettingsActionClose {
		t.Fatalf("KeyDown Escape = %+v, want Close", act)
	}

	rows := parseCursorRows(out.String())
	closeRow, closeCol := findTextCell(rows, "[×]")
	if closeRow == 0 || closeCol == 0 {
		t.Fatalf("could not locate [×] button in rendered modal rows: %+v", rows)
	}
	if act := m.HandleMouse(term.MouseCellEvent{
		Col: closeCol + 1, Row: closeRow, Action: protocol.MouseDown, Button: protocol.MouseButtonLeft,
	}); act.Kind != term.SettingsActionClose {
		t.Fatalf("click [×] at (%d,%d) = %+v, want Close", closeCol+1, closeRow, act)
	}

	// Backdrop clicks outside the centered card close the modal.
	for _, pt := range [][2]int{{1, 3}, {80, 24}, {40, 3}} {
		if act := m.HandleMouse(term.MouseCellEvent{
			Col: pt[0], Row: pt[1], Action: protocol.MouseDown, Button: protocol.MouseButtonLeft,
		}); act.Kind != term.SettingsActionClose {
			t.Fatalf("backdrop click (%d,%d) = %+v, want Close", pt[0], pt[1], act)
		}
	}

	// Click inside the card on a read-only status line must be absorbed (not close).
	if act := m.HandleMouse(term.MouseCellEvent{
		Col: 40, Row: closeRow + 2, Action: protocol.MouseDown, Button: protocol.MouseButtonLeft,
	}); act.Kind != term.SettingsActionNone {
		t.Fatalf("inside-card status click = %+v, want None", act)
	}

	// MouseUp and non-left clicks must be ignored.
	if act := m.HandleMouse(term.MouseCellEvent{
		Col: 1, Row: 3, Action: protocol.MouseUp, Button: protocol.MouseButtonLeft,
	}); act.Kind != term.SettingsActionNone {
		t.Fatalf("MouseUp backdrop = %+v, want None", act)
	}
	if act := m.HandleMouse(term.MouseCellEvent{
		Col: 1, Row: 3, Action: protocol.MouseDown, Button: protocol.MouseButtonRight,
	}); act.Kind != term.SettingsActionNone {
		t.Fatalf("Right click backdrop = %+v, want None", act)
	}
}

func TestSettingsModalNarrowAndShortTerminalsNeverCorruptTopBar(t *testing.T) {
	sizes := []term.WinSize{
		{Cols: 30, Rows: 12},
		{Cols: 20, Rows: 6},
		{Cols: 16, Rows: 5},
		{Cols: 80, Rows: 2},
	}
	for _, ws := range sizes {
		var out bytes.Buffer
		m := term.NewSettingsModal(&out)
		m.SetWinSize(ws)
		m.SetStatus(term.SettingsStatus{
			Transport:      "QUIC",
			Target:         "very-long-hostname.internal.example.com",
			Codec:          "h264",
			Encoder:        "h264_videotoolbox",
			BitrateKbps:    4000,
			CanvasWidth:    2560,
			CanvasHeight:   1440,
			ViewportWidth:  1280,
			ViewportHeight: 720,
			EffectiveDPR:   2,
			GraphicsMode:   term.GraphicsModeSHM,
			CDPProxyAddr:   "127.0.0.1:9222",
			ProfileDir:     "/very/long/path/to/personal/browser/profile/directory",
			Workspace:      "Agent Space (deep-research)",
		})
		if err := m.Render(); err != nil {
			t.Fatalf("Render(%+v) error = %v", ws, err)
		}
		rows := parseCursorRows(out.String())
		if ws.Rows <= term.TopBarRows {
			if len(rows) != 0 {
				t.Fatalf("ws=%+v wrote rows %v, want none", ws, rows)
			}
			continue
		}
		for row, line := range rows {
			if row <= term.TopBarRows || row > ws.Rows {
				t.Fatalf("ws=%+v addressed invalid row %d", ws, row)
			}
			if w := utf8.RuneCountInString(line); w > ws.Cols {
				t.Fatalf("ws=%+v row %d rune width %d exceeds Cols %d: %q", ws, row, w, ws.Cols, line)
			}
		}
	}
}

func TestSettingsModalInteractiveItemsKeyboardAndMouse(t *testing.T) {
	var out bytes.Buffer
	m := term.NewSettingsModal(&out)
	m.SetWinSize(term.WinSize{Cols: 80, Rows: 24})
	m.SetStatus(term.SettingsStatus{Transport: "SSH", Target: "box", Codec: "h264"})
	m.SetItems([]term.SettingsItem{
		{ID: "zoom", Label: "Page Zoom", Value: "100%", Kind: term.SettingsItemStepper},
		{ID: "dpr", Label: "DPR", Value: "auto", Kind: term.SettingsItemStepper},
		{ID: "quic", Label: "QUIC Acceleration", Value: "on", Kind: term.SettingsItemToggle},
		{ID: "disabled_zoom", Label: "Agent Zoom", Value: "—", Note: "User Space only", Kind: term.SettingsItemStepper, Disabled: true},
		{ID: "reset", Label: "Reset to Defaults", Kind: term.SettingsItemAction},
	})
	m.SetFeedback("Saved", false)
	if err := m.Render(); err != nil {
		t.Fatalf("Render() error = %v", err)
	}

	plain := stripANSI(out.String())
	for _, want := range []string{"Preferences", "Page Zoom", "100%", "DPR", "QUIC Acceleration", "Reset to Defaults", "Saved"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("modal with items missing %q:\n%s", want, plain)
		}
	}

	// First item ("zoom") starts selected: ArrowRight steps next, ArrowLeft steps prev.
	if act := m.HandleKey(protocol.KeyEvent{Action: protocol.KeyDown, Key: "ArrowRight"}); act != (term.SettingsAction{Kind: term.SettingsActionNext, ItemID: "zoom"}) {
		t.Fatalf("ArrowRight on zoom = %+v", act)
	}
	if act := m.HandleKey(protocol.KeyEvent{Action: protocol.KeyDown, Key: "ArrowLeft"}); act != (term.SettingsAction{Kind: term.SettingsActionPrev, ItemID: "zoom"}) {
		t.Fatalf("ArrowLeft on zoom = %+v", act)
	}

	// Move down to dpr, then quic, then disabled_zoom, then reset.
	if act := m.HandleKey(protocol.KeyEvent{Action: protocol.KeyDown, Key: "ArrowDown"}); act.Kind != term.SettingsActionSelect || act.ItemID != "dpr" {
		t.Fatalf("ArrowDown -> %+v, want Select dpr", act)
	}
	if act := m.HandleKey(protocol.KeyEvent{Action: protocol.KeyDown, Key: "j"}); act.Kind != term.SettingsActionSelect || act.ItemID != "quic" {
		t.Fatalf("j -> %+v, want Select quic", act)
	}
	if act := m.HandleKey(protocol.KeyEvent{Action: protocol.KeyDown, Key: "Enter"}); act != (term.SettingsAction{Kind: term.SettingsActionActivate, ItemID: "quic"}) {
		t.Fatalf("Enter on quic = %+v, want Activate quic", act)
	}
	if act := m.HandleKey(protocol.KeyEvent{Action: protocol.KeyDown, Key: "0"}); act != (term.SettingsAction{Kind: term.SettingsActionReset, ItemID: "quic"}) {
		t.Fatalf("0 on quic = %+v, want Reset quic", act)
	}
	if act := m.HandleKey(protocol.KeyEvent{Action: protocol.KeyDown, Key: "ArrowDown"}); act.ItemID != "disabled_zoom" {
		t.Fatalf("ArrowDown -> %+v, want disabled_zoom", act)
	}
	if act := m.HandleKey(protocol.KeyEvent{Action: protocol.KeyDown, Key: "ArrowRight"}); act.Kind != term.SettingsActionNone {
		t.Fatalf("ArrowRight on disabled item = %+v, want None", act)
	}
	if act := m.HandleKey(protocol.KeyEvent{Action: protocol.KeyDown, Key: "ArrowDown"}); act.ItemID != "reset" {
		t.Fatalf("ArrowDown -> %+v, want reset", act)
	}
	if act := m.HandleKey(protocol.KeyEvent{Action: protocol.KeyDown, Key: " "}); act != (term.SettingsAction{Kind: term.SettingsActionActivate, ItemID: "reset"}) {
		t.Fatalf("Space on reset = %+v, want Activate reset", act)
	}

	// Mouse clicks on stepper ‹ / › and Reset action.
	rows := parseCursorRows(out.String())
	zoomRow, prevCol := findTextCell(rows, "‹ 100% ›")
	if zoomRow == 0 {
		t.Fatalf("could not find zoom stepper in rows: %+v", rows)
	}
	if act := m.HandleMouse(term.MouseCellEvent{
		Col: prevCol, Row: zoomRow, Action: protocol.MouseDown, Button: protocol.MouseButtonLeft,
	}); act != (term.SettingsAction{Kind: term.SettingsActionPrev, ItemID: "zoom"}) {
		t.Fatalf("click ‹ on zoom = %+v, want Prev zoom", act)
	}
	if act := m.HandleMouse(term.MouseCellEvent{
		Col: prevCol + 7, Row: zoomRow, Action: protocol.MouseDown, Button: protocol.MouseButtonLeft,
	}); act != (term.SettingsAction{Kind: term.SettingsActionNext, ItemID: "zoom"}) {
		t.Fatalf("click › on zoom = %+v, want Next zoom", act)
	}
	resetRow, resetCol := findTextCell(rows, "Reset to Defaults")
	if act := m.HandleMouse(term.MouseCellEvent{
		Col: resetCol + 2, Row: resetRow, Action: protocol.MouseDown, Button: protocol.MouseButtonLeft,
	}); act != (term.SettingsAction{Kind: term.SettingsActionActivate, ItemID: "reset"}) {
		t.Fatalf("click Reset to Defaults = %+v, want Activate reset", act)
	}
}

func TestSettingsModalStepperResetKeyAndValueHitWithNote(t *testing.T) {
	var out bytes.Buffer
	m := term.NewSettingsModal(&out)
	m.SetWinSize(term.WinSize{Cols: 80, Rows: 24})
	m.SetStatus(term.SettingsStatus{Transport: "LOCAL", Target: "local", Codec: "raw"})
	m.SetItems([]term.SettingsItem{
		{ID: "zoom", Label: "Page Zoom", Value: "125%", Note: "0: reset", Kind: term.SettingsItemStepper},
		{ID: "graphics_mode", Label: "Kitty Graphics", Value: "auto", Note: "shm", Kind: term.SettingsItemStepper},
	})
	if err := m.Render(); err != nil {
		t.Fatalf("Render() error = %v", err)
	}

	if act := m.HandleKey(protocol.KeyEvent{Action: protocol.KeyDown, Key: "0"}); act != (term.SettingsAction{Kind: term.SettingsActionReset, ItemID: "zoom"}) {
		t.Fatalf("0 on zoom = %+v, want Reset zoom", act)
	}
	if act := m.HandleKey(protocol.KeyEvent{Action: protocol.KeyDown, Key: "Backspace"}); act != (term.SettingsAction{Kind: term.SettingsActionReset, ItemID: "zoom"}) {
		t.Fatalf("Backspace on zoom = %+v, want Reset zoom", act)
	}
	if act := m.HandleKey(protocol.KeyEvent{Action: protocol.KeyDown, Key: "Enter"}); act != (term.SettingsAction{Kind: term.SettingsActionNext, ItemID: "zoom"}) {
		t.Fatalf("Enter on zoom = %+v, want Next zoom", act)
	}

	rows := parseCursorRows(out.String())
	zoomRow, zoomStart := findTextCell(rows, "‹ 125% ›")
	if zoomRow == 0 {
		t.Fatalf("could not find zoom stepper in rows: %+v", rows)
	}
	if act := m.HandleMouse(term.MouseCellEvent{
		Col: zoomStart, Row: zoomRow, Action: protocol.MouseDown, Button: protocol.MouseButtonLeft,
	}); act != (term.SettingsAction{Kind: term.SettingsActionPrev, ItemID: "zoom"}) {
		t.Fatalf("click ‹ on zoom with note = %+v, want Prev zoom", act)
	}
	if act := m.HandleMouse(term.MouseCellEvent{
		Col: zoomStart + 3, Row: zoomRow, Action: protocol.MouseDown, Button: protocol.MouseButtonLeft,
	}); act != (term.SettingsAction{Kind: term.SettingsActionActivate, ItemID: "zoom"}) {
		t.Fatalf("click value 125%% = %+v, want Activate zoom", act)
	}
	if act := m.HandleMouse(term.MouseCellEvent{
		Col: zoomStart + 7, Row: zoomRow, Action: protocol.MouseDown, Button: protocol.MouseButtonLeft,
	}); act != (term.SettingsAction{Kind: term.SettingsActionNext, ItemID: "zoom"}) {
		t.Fatalf("click › on zoom with note = %+v, want Next zoom", act)
	}
	_, noteCol := findTextCell(rows, "(0: reset)")
	if act := m.HandleMouse(term.MouseCellEvent{
		Col: noteCol + 2, Row: zoomRow, Action: protocol.MouseDown, Button: protocol.MouseButtonLeft,
	}); act != (term.SettingsAction{Kind: term.SettingsActionSelect, ItemID: "zoom"}) {
		t.Fatalf("click note on zoom = %+v, want Select zoom", act)
	}

	gfxRow, gfxStart := findTextCell(rows, "‹ auto ›")
	if gfxRow == 0 {
		t.Fatalf("could not find graphics stepper in rows: %+v", rows)
	}
	if act := m.HandleMouse(term.MouseCellEvent{
		Col: gfxStart + 7, Row: gfxRow, Action: protocol.MouseDown, Button: protocol.MouseButtonLeft,
	}); act != (term.SettingsAction{Kind: term.SettingsActionNext, ItemID: "graphics_mode"}) {
		t.Fatalf("click › on graphics_mode with note = %+v, want Next graphics_mode", act)
	}
	if act := m.HandleMouse(term.MouseCellEvent{
		Col: gfxStart + 3, Row: gfxRow, Action: protocol.MouseDown, Button: protocol.MouseButtonLeft,
	}); act != (term.SettingsAction{Kind: term.SettingsActionActivate, ItemID: "graphics_mode"}) {
		t.Fatalf("click value auto = %+v, want Activate graphics_mode", act)
	}
}

func TestClearCanvasPaintsRowsBelowTopBarOnly(t *testing.T) {
	var out bytes.Buffer
	if err := term.ClearCanvas(&out, term.DefaultTheme(), term.WinSize{Cols: 40, Rows: 8}); err != nil {
		t.Fatalf("ClearCanvas() error = %v", err)
	}
	rows := parseCursorRows(out.String())
	if len(rows) != 6 {
		t.Fatalf("cleared row count = %d, want 6 (rows 3..8)", len(rows))
	}
	for row := 3; row <= 8; row++ {
		if _, ok := rows[row]; !ok {
			t.Fatalf("missing cleared row %d", row)
		}
	}
}

func stripANSI(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			i += 2
			for i < len(s) && (s[i] < 0x40 || s[i] > 0x7e) {
				i++
			}
			if i < len(s) {
				i++
			}
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func parseCursorRows(s string) map[int]string {
	rows := make(map[int]string)
	curRow := 0
	var cur strings.Builder
	flush := func() {
		if curRow > 0 {
			rows[curRow] = cur.String()
		}
		cur.Reset()
	}
	for i := 0; i < len(s); {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			start := i + 2
			end := start
			for end < len(s) && (s[end] < 0x40 || s[end] > 0x7e) {
				end++
			}
			if end < len(s) {
				if s[end] == 'H' {
					if rStr, _, ok := strings.Cut(s[start:end], ";"); ok {
						if r, err := strconv.Atoi(rStr); err == nil {
							flush()
							curRow = r
						}
					}
				}
				i = end + 1
				continue
			}
		}
		if curRow > 0 {
			cur.WriteByte(s[i])
		}
		i++
	}
	flush()
	return rows
}

func findTextCell(rows map[int]string, needle string) (int, int) {
	for row, line := range rows {
		idx := strings.Index(line, needle)
		if idx >= 0 {
			col := utf8.RuneCountInString(line[:idx]) + 1
			return row, col
		}
	}
	return 0, 0
}

func TestSettingsModalDisplaysChromaClarityMode(t *testing.T) {
	tests := []struct {
		name   string
		status term.SettingsStatus
		wants  []string
		forbid []string
	}{
		{
			name: "H264SoftwareFullChroma444",
			status: term.SettingsStatus{
				Transport: "SSH", Target: "devbox", Codec: "h264", Encoder: "libx264", Chroma: "4:4:4", BitrateKbps: 4000,
			},
			wants: []string{"h264 4:4:4 (libx264)", "4000 kbps"},
		},
		{
			name: "H264VAAPI420",
			status: term.SettingsStatus{
				Transport: "QUIC", Target: "devbox", Codec: "h264", Encoder: "h264_vaapi", Chroma: "4:2:0", BitrateKbps: 2500,
			},
			wants: []string{"h264 4:2:0 (h264_vaapi)", "2500 kbps"},
		},
		{
			name: "H264VideoToolboxPreservesChromaAt80Cols",
			status: term.SettingsStatus{
				Transport: "QUIC", Target: "mac", Codec: "h264", Encoder: "h264_videotoolbox", Chroma: "4:2:0", BitrateKbps: 2500,
			},
			wants: []string{"h264 4:2:0 (h264_vid"},
		},
		{
			name: "VP8420",
			status: term.SettingsStatus{
				Transport: "SSH", Target: "devbox", Codec: "vp8", Encoder: "libvpx", Chroma: "4:2:0", BitrateKbps: 1250,
			},
			wants: []string{"vp8 4:2:0 (libvpx)"},
		},
		{
			name: "RawOmitsChroma",
			status: term.SettingsStatus{
				Transport: "LOCAL", Target: "local", Codec: "raw", Encoder: "raw",
			},
			wants:  []string{"raw", "uncompressed"},
			forbid: []string{"4:4:4", "4:2:0"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			m := term.NewSettingsModal(&out)
			m.SetTheme(term.DefaultTheme())
			m.SetWinSize(term.WinSize{Cols: 80, Rows: 24})
			m.SetStatus(tc.status)
			if err := m.Render(); err != nil {
				t.Fatalf("Render() error = %v", err)
			}
			plain := stripANSI(out.String())
			for _, want := range tc.wants {
				if !strings.Contains(plain, want) {
					t.Fatalf("rendered modal missing %q:\n%s", want, plain)
				}
			}
			for _, bad := range tc.forbid {
				if strings.Contains(plain, bad) {
					t.Fatalf("rendered modal unexpectedly contains %q:\n%s", bad, plain)
				}
			}
		})
	}
}
