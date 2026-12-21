package term

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"strings"

	"github.com/lw396/termcast-browser/internal/protocol"
)

type navRowWriter struct {
	buf   *bytes.Buffer
	col   int
	width int
}

type navButtonSpec struct {
	label string
	kind  TopBarActionKind
}

type tabRenderSpan struct {
	startCol int
	width    int
}

type tabTailSpec struct {
	page     protocol.PageSummary
	span     tabRenderSpan
	used     int
	active   bool
	hasClose bool
}

type pauseBadge struct {
	label string
	style string
	space string
}

type toastPill struct {
	label string
	style string
}

func (b *TopBar) Render() error {
	if b.out == nil {
		return errors.New("term: topbar output is nil")
	}

	b.mu.Lock()
	var buf bytes.Buffer
	buf.WriteString(syncOutputBegin)
	b.writeWindowTitleLocked(&buf)
	b.renderLayoutLocked(&buf, max(b.width, 1))
	if b.focus == FocusAddressBar && b.cursorCol > 0 {
		fmt.Fprintf(&buf, "\x1b[2;%dH%s", b.cursorCol, showCursor)
	} else {
		buf.WriteString(hideCursor)
	}
	buf.WriteString(syncOutputEnd)
	out := b.out
	b.mu.Unlock()

	_, err := out.Write(buf.Bytes())
	return err
}

func (b *TopBar) renderLayoutLocked(buf *bytes.Buffer, width int) {
	b.hits = b.hits[:0]
	b.hitsDirty = false
	b.cursorCol = 0

	b.renderTabRowLocked(buf, width)
	b.renderNavAddressRowLocked(buf, width)
}

func (b *TopBar) writeWindowTitleLocked(buf *bytes.Buffer) {
	title := b.windowTitleLocked()
	if title == b.lastWindowTitle {
		return
	}
	b.lastWindowTitle = title
	fmt.Fprintf(buf, "\x1b]2;%s\x1b\\", title)
}

func (b *TopBar) windowTitleLocked() string {
	if page, ok := b.state.FocusedPage(); ok {
		raw := cmp.Or(strings.TrimSpace(page.Title), shortURLTitle(b.focusedPageURLLocked()), defaultWindowTitle)
		return sanitizeWindowTitle(raw)
	}
	return defaultWindowTitle
}

func (b *TopBar) renderTabRowLocked(buf *bytes.Buffer, width int) {
	buf.WriteString("\x1b[1;1H")
	buf.WriteString(b.theme.BarStyle(b.theme.Muted))

	newBtnW := displayWidth(newTabBtnLabel)
	safeEnd := row1ContentLimit(width)
	var col int

	pages := b.state.Pages
	if len(pages) == 0 {
		col = b.renderPlaceholderTabLocked(buf, safeEnd-newBtnW)
	} else {
		col = b.renderTabsLocked(buf, pages, safeEnd-newBtnW)
	}

	if col-1+newBtnW <= width {
		buf.WriteString(b.theme.BarStyle(b.theme.Muted))
		buf.WriteString(newTabBtnLabel)
		b.addHitLocked(hitRegion{
			row:      1,
			startCol: col,
			endCol:   col + newBtnW - 1,
			action:   TopBarAction{Kind: TopBarActionNewTab},
		})
		col += newBtnW
	}

	if col <= width {
		buf.WriteString(b.theme.BarStyle(b.theme.Muted))
		buf.WriteString(strings.Repeat(" ", width-col+1))
	}
	buf.WriteString(ansiReset)
}

func row1ContentLimit(width int) int {
	if width >= minWidthForSafeZone {
		return width - row1SafeRightMargin
	}
	return width
}

func (b *TopBar) renderPlaceholderTabLocked(buf *bytes.Buffer, maxEnd int) int {
	if maxEnd < minTabDisplayWidth {
		return 1
	}
	tabW := min(maxTabDisplayWidth, maxEnd)
	text := truncateDisplay(newTabTitle, max(1, tabW-2))
	writePaddedText(buf, text, tabW)
	return 1 + tabW
}

func (b *TopBar) renderTabsLocked(buf *bytes.Buffer, pages []protocol.PageSummary, maxEnd int) int {
	if maxEnd < minTabDisplayWidth {
		return 1
	}
	col := 1
	perTabW := computePerTabWidth(len(pages), maxEnd)
	for i, page := range pages {
		remaining := maxEnd - col + 1
		if remaining < minTabDisplayWidth {
			break
		}
		tabW := min(perTabW, remaining)
		active := page.PageID == b.state.FocusedPageID
		col = b.renderTabLocked(buf, page, tabRenderSpan{startCol: col, width: tabW})
		if i < len(pages)-1 && col <= maxEnd {
			nextActive := pages[i+1].PageID == b.state.FocusedPageID
			b.writeTabDividerLocked(buf, active || nextActive)
			col++
		}
	}
	return col
}

func (b *TopBar) renderNavAddressRowLocked(buf *bytes.Buffer, width int) {
	buf.WriteString("\x1b[2;1H")
	buf.WriteString(b.theme.BarStyle(b.theme.Muted))

	row := &navRowWriter{buf: buf, col: 1, width: width}
	b.renderNavClusterLocked(row)

	if b.focus == FocusAddressBar {
		b.renderAddressEditModeLocked(buf, row.col, width)
	} else {
		b.renderAddressBrowseModeLocked(buf, row.col, width)
	}
	buf.WriteString(ansiReset)
}

func (b *TopBar) renderNavClusterLocked(row *navRowWriter) {
	b.renderNavButtonLocked(row, navButtonSpec{label: backBtnLabel, kind: TopBarActionBack})
	b.renderNavButtonLocked(row, navButtonSpec{label: forwardBtnLabel, kind: TopBarActionForward})
	b.renderNavButtonLocked(row, navButtonSpec{label: reloadBtnLabel, kind: TopBarActionReload})
	if row.col <= row.width {
		row.buf.WriteByte(' ')
		row.col++
	}
}

func (b *TopBar) renderNavButtonLocked(row *navRowWriter, spec navButtonSpec) {
	w := displayWidth(spec.label)
	if row.col-1+w > row.width {
		return
	}
	row.buf.WriteString(spec.label)
	b.addHitLocked(hitRegion{
		row:      2,
		startCol: row.col,
		endCol:   row.col + w - 1,
		action:   TopBarAction{Kind: spec.kind},
	})
	row.col += w
}

func (b *TopBar) renderAddressEditModeLocked(buf *bytes.Buffer, startCol, width int) {
	avail := width - startCol
	toast := b.toastPillLocked()
	toastW, cancelW, settingsW := displayWidth(toast.label), displayWidth(cancelAddrLabel), displayWidth(settingsBtnLabel)

	showCancel := avail >= cancelW+8
	rightW := 0
	if showCancel {
		rightW += cancelW + 1
	}
	showSettings := showCancel && avail >= rightW+settingsW+8
	if showSettings {
		rightW += settingsW + 1
	}
	showToast := toast.label != "" && avail >= rightW+toastW+8
	if showToast {
		rightW += toastW + 1
	}

	b.renderAddressEditFieldLocked(buf, startCol, width-rightW)
	if showToast {
		b.writeToastPillLocked(buf, toast)
	}
	if showSettings {
		end := width - cancelW - 1
		b.writeSettingsButtonLocked(buf, end-settingsW+1, end)
	}
	if !showCancel {
		return
	}

	buf.WriteString(b.theme.BarStyle(b.theme.Muted))
	buf.WriteByte(' ')
	buf.WriteString(cancelAddrLabel)
	b.addHitLocked(hitRegion{
		row:      2,
		startCol: width - cancelW + 1,
		endCol:   width,
		action:   TopBarAction{Kind: TopBarActionCancelAddress},
	})
}

func (b *TopBar) renderAddressEditFieldLocked(buf *bytes.Buffer, startCol, endCol int) {
	fieldW := endCol - startCol + 1
	if fieldW <= 0 {
		return
	}

	b.addHitLocked(hitRegion{
		row:      2,
		startCol: startCol,
		endCol:   endCol,
		action:   TopBarAction{Kind: TopBarActionFocusAddress},
	})

	bg := b.theme.FieldBG
	if b.selectedAll {
		bg = b.theme.SelectionBG
	}
	buf.WriteString(b.theme.FillStyle(b.theme.FG, bg, false))

	innerW := max(1, fieldW-2)
	visible, cursorOffset := sliceAddressWindow(b.editBuf, b.cursor, innerW)
	writePaddedText(buf, visible, fieldW)
	b.cursorCol = min(endCol, startCol+1+cursorOffset)
}

func (b *TopBar) toastPillLocked() toastPill {
	if b.toastText == "" {
		return toastPill{}
	}
	style := b.theme.FillStyle(b.theme.FG, b.theme.FieldBG, false)
	if b.toastAlert {
		style = b.theme.FillStyle(b.theme.Red, b.theme.RedBG, true)
	}
	return toastPill{
		label: " " + b.toastText + " ",
		style: style,
	}
}

func (b *TopBar) writeToastPillLocked(buf *bytes.Buffer, toast toastPill) {
	buf.WriteString(b.theme.BarStyle(b.theme.Muted))
	buf.WriteByte(' ')
	buf.WriteString(toast.style)
	buf.WriteString(toast.label)
}

func (b *TopBar) renderAddressBrowseModeLocked(buf *bytes.Buffer, startCol, width int) {
	avail := width - startCol
	toast := b.toastPillLocked()
	badge := b.agentPauseBadgeLocked()

	toastW, badgeW, settingsW := displayWidth(toast.label), displayWidth(badge.label), displayWidth(settingsBtnLabel)
	showSettings := avail >= settingsW+4
	rightW := 0
	if showSettings {
		rightW += settingsW + 1
	}
	showToast := toast.label != "" && avail >= rightW+toastW+8
	if showToast {
		rightW += toastW + 1
	}
	showBadge := badge.label != "" && avail >= rightW+badgeW+8
	if showBadge {
		rightW += badgeW + 1
	}

	b.renderAddressBrowseFieldLocked(buf, startCol, width-rightW)
	if showToast {
		b.writeToastPillLocked(buf, toast)
	}
	if showBadge {
		badgeEnd := width
		if showSettings {
			badgeEnd -= settingsW + 1
		}
		buf.WriteString(b.theme.BarStyle(b.theme.Muted))
		buf.WriteByte(' ')
		buf.WriteString(badge.style)
		buf.WriteString(badge.label)
		b.addHitLocked(hitRegion{
			row:      2,
			startCol: badgeEnd - badgeW + 1,
			endCol:   badgeEnd,
			action:   TopBarAction{Kind: TopBarActionTogglePause, Space: badge.space},
		})
	}
	if showSettings {
		b.writeSettingsButtonLocked(buf, width-settingsW+1, width)
	}
}

func (b *TopBar) writeSettingsButtonLocked(buf *bytes.Buffer, startCol, endCol int) {
	buf.WriteString(b.theme.BarStyle(b.theme.Muted))
	buf.WriteByte(' ')
	if b.focus == FocusSettings {
		buf.WriteString(b.theme.FillStyle(b.theme.FG, b.theme.SurfaceActive, true))
	}
	buf.WriteString(settingsBtnLabel)
	b.addHitLocked(hitRegion{
		row:      2,
		startCol: startCol,
		endCol:   endCol,
		action:   TopBarAction{Kind: TopBarActionToggleSettings},
	})
}

func (b *TopBar) renderAddressBrowseFieldLocked(buf *bytes.Buffer, startCol, endCol int) {
	fieldW := endCol - startCol + 1
	if fieldW <= 0 {
		return
	}

	b.addHitLocked(hitRegion{
		row:      2,
		startCol: startCol,
		endCol:   endCol,
		action:   TopBarAction{Kind: TopBarActionFocusAddress},
	})

	rawURL := b.focusedPageURLLocked()
	fg := b.theme.FG
	displayText := rawURL
	if displayText == "" || displayText == aboutBlankURL {
		displayText = aboutBlankURL
		fg = b.theme.Muted
	}

	buf.WriteString(b.theme.FillStyle(fg, b.theme.FieldBG, false))
	visible := truncateDisplay(displayText, max(1, fieldW-2))
	writePaddedText(buf, visible, fieldW)
}

func writePaddedText(buf *bytes.Buffer, text string, totalW int) {
	buf.WriteByte(' ')
	buf.WriteString(text)
	if pad := totalW - 1 - displayWidth(text); pad > 0 {
		buf.WriteString(strings.Repeat(" ", pad))
	}
}

func (b *TopBar) writeTabDividerLocked(buf *bytes.Buffer, adjacentActive bool) {
	buf.WriteString(b.theme.BarStyle(b.theme.Subtle))
	if adjacentActive {
		buf.WriteByte(' ')
		return
	}
	buf.WriteString("│")
}

func (b *TopBar) renderTabLocked(buf *bytes.Buffer, page protocol.PageSummary, span tabRenderSpan) int {
	active := page.PageID == b.state.FocusedPageID
	hasClose := page.Kind != protocol.WorkspaceAgent
	closeW := 0
	if hasClose {
		closeW = 2
	}

	dot, dotColor := b.agentDotLocked(page)
	dotW := displayWidth(dot)
	label := formatPageLabel(page, b.pendingPageID, b.pendingURL)
	truncated := truncateDisplay(label, max(1, span.width-2-dotW-closeW))

	textStyle := b.tabTextStyle(active)
	buf.WriteString(textStyle)
	buf.WriteByte(' ')
	if dot != "" {
		buf.WriteString(b.tabDotStyle(dotColor, active))
		buf.WriteString(dot)
		buf.WriteString(textStyle)
	}
	buf.WriteString(truncated)
	used := 1 + dotW + displayWidth(truncated)

	selectEnd := b.finishTabTailLocked(buf, tabTailSpec{
		page: page, span: span, used: used, active: active, hasClose: hasClose,
	})
	b.addHitLocked(hitRegion{
		row:      1,
		startCol: span.startCol,
		endCol:   max(span.startCol, selectEnd),
		action:   TopBarAction{Kind: TopBarActionSelectTab, PageID: page.PageID},
	})
	return span.startCol + span.width
}

func (b *TopBar) finishTabTailLocked(buf *bytes.Buffer, spec tabTailSpec) int {
	if !spec.hasClose {
		if spec.used < spec.span.width {
			buf.WriteString(strings.Repeat(" ", spec.span.width-spec.used))
		}
		return spec.span.startCol + spec.span.width - 1
	}
	pad := max(1, spec.span.width-spec.used-2)
	buf.WriteString(strings.Repeat(" ", pad))
	closeStart := spec.span.startCol + spec.used + pad
	buf.WriteString(b.tabCloseStyle(spec.active))
	buf.WriteString("× ")
	b.addHitLocked(hitRegion{
		row:      1,
		startCol: closeStart,
		endCol:   spec.span.startCol + spec.span.width - 1,
		action:   TopBarAction{Kind: TopBarActionCloseTab, PageID: spec.page.PageID},
	})
	return closeStart - 1
}

func (b *TopBar) tabTextStyle(active bool) string {
	if active {
		return b.theme.FillStyle(b.theme.FG, b.theme.SurfaceActive, true)
	}
	return b.theme.BarStyle(b.theme.Muted)
}

func (b *TopBar) tabDotStyle(color RGB, active bool) string {
	if active {
		return b.theme.FillStyle(color, b.theme.SurfaceActive, false)
	}
	return b.theme.BarStyle(color)
}

func (b *TopBar) tabCloseStyle(active bool) string {
	if active {
		return b.theme.FillStyle(b.theme.Muted, b.theme.SurfaceActive, false)
	}
	return b.theme.BarStyle(b.theme.Subtle)
}

func (b *TopBar) agentPauseBadgeLocked() pauseBadge {
	page, ok := b.state.FocusedPage()
	if !ok || page.Kind != protocol.WorkspaceAgent {
		return pauseBadge{}
	}
	space := page.EffectiveSpace()
	if page.AgentPaused {
		return pauseBadge{
			label: " ‖ PAUSED ",
			style: b.theme.FillStyle(b.theme.Red, b.theme.RedBG, true),
			space: space,
		}
	}
	return pauseBadge{
		label: " ● LIVE ",
		style: b.theme.FillStyle(b.theme.Green, b.theme.GreenBG, true),
		space: space,
	}
}

func (b *TopBar) agentDotLocked(page protocol.PageSummary) (string, RGB) {
	if page.Kind != protocol.WorkspaceAgent {
		return "", RGB{}
	}
	if page.AgentPaused {
		return "‖ ", b.theme.Red
	}
	return "● ", b.theme.Green
}
