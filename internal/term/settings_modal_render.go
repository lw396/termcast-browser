package term

import (
	"bytes"
	"cmp"
	"fmt"
	"strings"
)

type modalBodyRowKind uint8

const (
	modalRowStatusPair modalBodyRowKind = iota
	modalRowStatusSingle
	modalRowDivider
	modalRowItem
	modalRowFooter
)

type statusField struct {
	label string
	value string
}

type modalBodyRow struct {
	kind    modalBodyRowKind
	left    statusField
	right   statusField
	title   string
	itemIdx int
}

type cardRowSpec struct {
	termRow int
	cardIdx int
	cardH   int
	cardW   int
	body    []modalBodyRow
}

type itemRowRenderSpec struct {
	termRow int
	innerW  int
	idx     int
	bg      RGB
}

type itemHitSpec struct {
	termRow      int
	contentStart int
	innerW       int
	ctrlCol      int
	baseCtrlW    int
	idx          int
	item         SettingsItem
}

func (m *SettingsModal) renderLayoutLocked(buf *bytes.Buffer) {
	m.hits = m.hits[:0]
	m.bounds = modalRect{}
	m.layoutDirty = false

	availCols, availRows := m.ws.Cols, m.ws.Rows-TopBarRows
	if availCols <= 0 || availRows <= 0 {
		return
	}

	cardW := computeModalCardWidth(availCols)
	body := m.buildBodyRowsLocked(max(0, cardW-2))
	cardH := min(availRows, len(body)+2)
	cardLeft := (availCols-cardW)/2 + 1
	cardTop := TopBarRows + 1 + (availRows-cardH)/2
	m.bounds = modalRect{
		left:   cardLeft,
		top:    cardTop,
		right:  cardLeft + cardW - 1,
		bottom: cardTop + cardH - 1,
	}

	m.paintCanvasRowsLocked(buf, cardRowSpec{cardH: cardH, cardW: cardW, body: body})
}

func (m *SettingsModal) paintCanvasRowsLocked(buf *bytes.Buffer, base cardRowSpec) {
	backdrop := m.theme.BarStyle(m.theme.FG)
	leftPad := strings.Repeat(" ", m.bounds.left-1)
	rightPad := strings.Repeat(" ", max(0, m.ws.Cols-m.bounds.right))
	fullBlank := strings.Repeat(" ", m.ws.Cols)

	for row := TopBarRows + 1; row <= m.ws.Rows; row++ {
		fmt.Fprintf(buf, "\x1b[%d;1H", row)
		if row < m.bounds.top || row > m.bounds.bottom {
			buf.WriteString(backdrop)
			buf.WriteString(fullBlank)
			buf.WriteString(ansiReset)
			continue
		}
		if leftPad != "" {
			buf.WriteString(backdrop)
			buf.WriteString(leftPad)
		}
		spec := base
		spec.termRow = row
		spec.cardIdx = row - m.bounds.top
		m.renderCardRowLocked(buf, spec)
		if rightPad != "" {
			buf.WriteString(backdrop)
			buf.WriteString(rightPad)
		}
		buf.WriteString(ansiReset)
	}
}

func (m *SettingsModal) renderCardRowLocked(buf *bytes.Buffer, spec cardRowSpec) {
	if spec.cardIdx == 0 {
		m.renderTopBorderLocked(buf, spec.termRow, spec.cardW)
		return
	}
	if spec.cardIdx == spec.cardH-1 && spec.cardH >= 2 {
		m.renderBottomBorderLocked(buf, spec.cardW)
		return
	}
	bodyIdx := spec.cardIdx - 1
	if bodyIdx < 0 || bodyIdx >= len(spec.body) {
		m.renderEmptyCardLineLocked(buf, spec.cardW)
		return
	}
	m.renderBodyRowLocked(buf, spec, spec.body[bodyIdx])
}

func (m *SettingsModal) renderTopBorderLocked(buf *bytes.Buffer, termRow, cardW int) {
	borderStyle := m.theme.FillStyle(m.theme.Subtle, m.theme.FieldBG, false)
	if cardW <= 2 {
		buf.WriteString(borderStyle)
		buf.WriteString(strings.Repeat("─", cardW))
		return
	}

	innerW := cardW - 2
	closeW := displayWidth(modalCloseLabel)
	showClose := innerW >= closeW+2
	titleText := fitModalTitle(innerW, closeW, showClose)

	buf.WriteString(borderStyle)
	buf.WriteString("╭")
	used := 0
	if innerW > displayWidth(titleText)+1 {
		buf.WriteString("─")
		used++
	}
	if titleText != "" {
		buf.WriteString(m.theme.FillStyle(m.theme.FG, m.theme.FieldBG, true))
		buf.WriteString(titleText)
		used += displayWidth(titleText)
	}
	buf.WriteString(borderStyle)
	if !showClose {
		buf.WriteString(strings.Repeat("─", max(0, innerW-used)))
		buf.WriteString("╮")
		return
	}

	fillW := max(0, innerW-used-closeW-1)
	buf.WriteString(strings.Repeat("─", fillW))
	closeStart := m.bounds.left + 1 + used + fillW
	buf.WriteString(m.theme.FillStyle(m.theme.Muted, m.theme.FieldBG, true))
	buf.WriteString(modalCloseLabel)
	m.addHitLocked(modalHit{
		row: termRow, startCol: closeStart, endCol: closeStart + closeW - 1,
		itemIdx: -1, action: SettingsAction{Kind: SettingsActionClose},
	})
	buf.WriteString(borderStyle)
	buf.WriteString("─╮")
}

func fitModalTitle(innerW, closeW int, showClose bool) string {
	titleText := " Settings "
	maxTitleW := innerW
	if showClose {
		maxTitleW = max(0, innerW-closeW-2)
	}
	if displayWidth(titleText) > maxTitleW {
		return truncateDisplay("Settings", maxTitleW)
	}
	return titleText
}

func (m *SettingsModal) renderBottomBorderLocked(buf *bytes.Buffer, cardW int) {
	buf.WriteString(m.theme.FillStyle(m.theme.Subtle, m.theme.FieldBG, false))
	if cardW <= 2 {
		buf.WriteString(strings.Repeat("─", cardW))
		return
	}
	buf.WriteString("╰")
	buf.WriteString(strings.Repeat("─", cardW-2))
	buf.WriteString("╯")
}

func (m *SettingsModal) renderEmptyCardLineLocked(buf *bytes.Buffer, cardW int) {
	borderStyle := m.theme.FillStyle(m.theme.Subtle, m.theme.FieldBG, false)
	if cardW <= 2 {
		buf.WriteString(borderStyle)
		buf.WriteString(strings.Repeat(" ", cardW))
		return
	}
	buf.WriteString(borderStyle)
	buf.WriteString("│")
	buf.WriteString(strings.Repeat(" ", cardW-2))
	buf.WriteString("│")
}

func (m *SettingsModal) renderBodyRowLocked(buf *bytes.Buffer, spec cardRowSpec, row modalBodyRow) {
	if spec.cardW <= 2 {
		m.renderEmptyCardLineLocked(buf, spec.cardW)
		return
	}
	innerW := spec.cardW - 2
	switch row.kind {
	case modalRowDivider:
		m.renderSectionDividerLocked(buf, innerW, row.title)
	case modalRowStatusPair:
		m.renderStatusPairLocked(buf, innerW, row)
	case modalRowStatusSingle:
		m.renderStatusSingleLocked(buf, innerW, row.left)
	case modalRowItem:
		m.renderItemRowLocked(buf, itemRowRenderSpec{termRow: spec.termRow, innerW: innerW, idx: row.itemIdx})
	case modalRowFooter:
		m.renderFooterRowLocked(buf, innerW)
	}
}

func (m *SettingsModal) renderSectionDividerLocked(buf *bytes.Buffer, innerW int, title string) {
	borderStyle := m.theme.FillStyle(m.theme.Subtle, m.theme.FieldBG, false)
	titleStyle := m.theme.FillStyle(m.theme.Muted, m.theme.FieldBG, true)
	buf.WriteString(borderStyle)
	buf.WriteString("├")
	if title == "" || innerW < 4 {
		buf.WriteString(strings.Repeat("─", innerW))
		buf.WriteString("┤")
		return
	}
	label := truncateDisplay(" "+title+" ", innerW-1)
	buf.WriteString("─")
	buf.WriteString(titleStyle)
	buf.WriteString(label)
	buf.WriteString(borderStyle)
	buf.WriteString(strings.Repeat("─", max(0, innerW-1-displayWidth(label))))
	buf.WriteString("┤")
}

func (m *SettingsModal) renderStatusPairLocked(buf *bytes.Buffer, innerW int, row modalBodyRow) {
	borderStyle := m.theme.FillStyle(m.theme.Subtle, m.theme.FieldBG, false)
	buf.WriteString(borderStyle)
	buf.WriteString("│")
	contentW := max(0, innerW-2)
	halfW := (contentW - 2) / 2
	rightW := contentW - 2 - halfW

	buf.WriteByte(' ')
	m.writeStatusCellLocked(buf, row.left, halfW)
	buf.WriteString(m.theme.FillStyle(m.theme.FG, m.theme.FieldBG, false))
	buf.WriteString("  ")
	m.writeStatusCellLocked(buf, row.right, rightW)
	buf.WriteString(borderStyle)
	buf.WriteString(" │")
}

func (m *SettingsModal) renderStatusSingleLocked(buf *bytes.Buffer, innerW int, field statusField) {
	borderStyle := m.theme.FillStyle(m.theme.Subtle, m.theme.FieldBG, false)
	buf.WriteString(borderStyle)
	buf.WriteString("│")
	if innerW <= 2 {
		buf.WriteString(strings.Repeat(" ", innerW))
		buf.WriteString("│")
		return
	}
	buf.WriteByte(' ')
	m.writeStatusCellLocked(buf, field, innerW-2)
	buf.WriteString(borderStyle)
	buf.WriteString(" │")
}

func (m *SettingsModal) writeStatusCellLocked(buf *bytes.Buffer, field statusField, width int) {
	if width <= 0 {
		return
	}
	labelStyle := m.theme.FillStyle(m.theme.Muted, m.theme.FieldBG, false)
	valStyle := m.theme.FillStyle(m.theme.FG, m.theme.FieldBG, false)

	labelW := min(9, max(1, width/3))
	if displayWidth(field.label)+1 > width {
		buf.WriteString(valStyle)
		writeFixedWidth(buf, truncateDisplay(field.label+" "+field.value, width), width)
		return
	}
	buf.WriteString(labelStyle)
	writeFixedWidth(buf, truncateDisplay(field.label, labelW), labelW)
	buf.WriteByte(' ')

	valW := max(0, width-labelW-1)
	buf.WriteString(valStyle)
	writeFixedWidth(buf, truncateDisplay(field.value, valW), valW)
}

func (m *SettingsModal) renderItemRowLocked(buf *bytes.Buffer, spec itemRowRenderSpec) {
	borderStyle := m.theme.FillStyle(m.theme.Subtle, m.theme.FieldBG, false)
	buf.WriteString(borderStyle)
	buf.WriteString("│")
	if spec.innerW <= 2 {
		buf.WriteString(strings.Repeat(" ", spec.innerW))
		buf.WriteString("│")
		return
	}

	item := m.items[spec.idx]
	selected := spec.idx == m.selected
	spec.bg = m.theme.FieldBG
	if selected {
		spec.bg = m.theme.SurfaceActive
	}
	fg := m.theme.FG
	if item.Disabled {
		fg = m.theme.Muted
	}
	buf.WriteString(m.theme.FillStyle(fg, spec.bg, selected && !item.Disabled))
	buf.WriteByte(' ')
	if item.Kind == SettingsItemAction {
		m.renderActionItemBodyLocked(buf, spec)
	} else {
		m.renderControlItemBodyLocked(buf, spec)
	}
	buf.WriteByte(' ')
	buf.WriteString(borderStyle)
	buf.WriteString("│")
}

func (m *SettingsModal) renderActionItemBodyLocked(buf *bytes.Buffer, spec itemRowRenderSpec) {
	item := m.items[spec.idx]
	availW := spec.innerW - 2
	writeFixedWidth(buf, truncateDisplay(itemPrefix(spec.idx == m.selected)+item.Label, availW), availW)
	if item.Disabled {
		return
	}
	contentStart := m.bounds.left + 1
	m.addHitLocked(modalHit{
		row:      spec.termRow,
		startCol: contentStart,
		endCol:   contentStart + spec.innerW - 1,
		itemIdx:  spec.idx,
		action:   SettingsAction{Kind: SettingsActionActivate, ItemID: item.ID},
	})
}

func (m *SettingsModal) renderControlItemBodyLocked(buf *bytes.Buffer, spec itemRowRenderSpec) {
	item := m.items[spec.idx]
	availW := spec.innerW - 2
	ctrl := formatItemControl(item)
	ctrlW := displayWidth(ctrl)
	label := truncateDisplay(itemPrefix(spec.idx == m.selected)+item.Label, max(1, availW-ctrlW-1))
	buf.WriteString(label)
	used := displayWidth(label)
	gap := max(1, availW-used-ctrlW)
	buf.WriteString(strings.Repeat(" ", gap))

	if item.Disabled {
		buf.WriteString(m.theme.FillStyle(m.theme.Muted, spec.bg, false))
	}
	shownCtrl := truncateDisplay(ctrl, max(0, availW-used-gap))
	buf.WriteString(shownCtrl)
	if padRight := max(0, availW-used-gap-displayWidth(shownCtrl)); padRight > 0 {
		buf.WriteString(strings.Repeat(" ", padRight))
	}

	contentStart := m.bounds.left + 1
	shownW := displayWidth(shownCtrl)
	m.registerItemHitsLocked(itemHitSpec{
		termRow:      spec.termRow,
		contentStart: contentStart,
		innerW:       spec.innerW,
		ctrlCol:      contentStart + 1 + used + gap,
		baseCtrlW:    min(displayWidth(formatItemControlBase(item)), shownW),
		idx:          spec.idx,
		item:         item,
	})
}

func itemPrefix(selected bool) string {
	if selected {
		return "▸ "
	}
	return "  "
}

func (m *SettingsModal) registerItemHitsLocked(s itemHitSpec) {
	if !s.item.Disabled {
		switch s.item.Kind {
		case SettingsItemStepper:
			if s.baseCtrlW >= 3 {
				nextEnd := s.ctrlCol + s.baseCtrlW - 1
				nextStart := max(s.ctrlCol+2, nextEnd-1)
				m.addHitLocked(modalHit{
					row: s.termRow, startCol: s.ctrlCol, endCol: s.ctrlCol + 1,
					itemIdx: s.idx, action: SettingsAction{Kind: SettingsActionPrev, ItemID: s.item.ID},
				})
				m.addHitLocked(modalHit{
					row: s.termRow, startCol: nextStart, endCol: nextEnd,
					itemIdx: s.idx, action: SettingsAction{Kind: SettingsActionNext, ItemID: s.item.ID},
				})
				if valStart, valEnd := s.ctrlCol+2, nextStart-1; valEnd >= valStart {
					m.addHitLocked(modalHit{
						row: s.termRow, startCol: valStart, endCol: valEnd,
						itemIdx: s.idx, action: SettingsAction{Kind: SettingsActionActivate, ItemID: s.item.ID},
					})
				}
			}
		case SettingsItemToggle:
			if s.baseCtrlW > 0 {
				m.addHitLocked(modalHit{
					row: s.termRow, startCol: s.ctrlCol, endCol: s.ctrlCol + s.baseCtrlW - 1,
					itemIdx: s.idx, action: SettingsAction{Kind: SettingsActionActivate, ItemID: s.item.ID},
				})
			}
		}
	}
	m.addHitLocked(modalHit{
		row:      s.termRow,
		startCol: s.contentStart,
		endCol:   s.contentStart + s.innerW - 1,
		itemIdx:  s.idx,
		action:   SettingsAction{Kind: SettingsActionSelect, ItemID: s.item.ID},
	})
}

func (m *SettingsModal) renderFooterRowLocked(buf *bytes.Buffer, innerW int) {
	borderStyle := m.theme.FillStyle(m.theme.Subtle, m.theme.FieldBG, false)
	buf.WriteString(borderStyle)
	buf.WriteString("│")
	if innerW <= 2 {
		buf.WriteString(strings.Repeat(" ", innerW))
		buf.WriteString("│")
		return
	}

	hint := "Esc / Ctrl+, Close"
	if len(m.items) > 0 {
		hint = "↑/↓ Select  ←/→ Change  0 Reset  Esc Close"
	}
	textStyle := m.theme.FillStyle(m.theme.Muted, m.theme.FieldBG, false)
	text := hint
	if m.feedback != "" {
		fg := m.theme.Green
		if m.feedbackErr {
			fg = m.theme.Red
		}
		textStyle = m.theme.FillStyle(fg, m.theme.FieldBG, false)
		text = m.feedback
	}
	buf.WriteString(textStyle)
	buf.WriteByte(' ')
	writeFixedWidth(buf, truncateDisplay(text, innerW-2), innerW-2)
	buf.WriteByte(' ')
	buf.WriteString(borderStyle)
	buf.WriteString("│")
}

func (m *SettingsModal) buildBodyRowsLocked(innerW int) []modalBodyRow {
	s := m.status
	transportVal := formatTransportTarget(s)
	codecVal := formatCodecEncoder(s)
	bitrateVal := formatBitrate(s)
	canvasVal := formatDimensions(s.CanvasWidth, s.CanvasHeight, " px")
	viewportVal := formatViewportDPR(s)
	graphicsVal := cmp.Or(string(s.GraphicsMode), modalEmptyValue)
	workspaceVal := cmp.Or(s.Workspace, modalEmptyValue)
	cdpVal := cmp.Or(s.CDPProxyAddr, modalEmptyValue)
	profileVal := cmp.Or(s.ProfileDir, modalEmptyValue)

	var rows []modalBodyRow
	if innerW >= modalTwoColMinInnerW {
		rows = append(rows,
			modalBodyRow{kind: modalRowStatusPair, left: statusField{"Transport", transportVal}, right: statusField{"Workspace", workspaceVal}},
			modalBodyRow{kind: modalRowStatusPair, left: statusField{"Codec", codecVal}, right: statusField{"Bitrate", bitrateVal}},
			modalBodyRow{kind: modalRowStatusPair, left: statusField{"Canvas", canvasVal}, right: statusField{"Viewport", viewportVal}},
			modalBodyRow{kind: modalRowStatusPair, left: statusField{"Graphics", graphicsVal}, right: statusField{"CDP Proxy", cdpVal}},
			modalBodyRow{kind: modalRowStatusSingle, left: statusField{"Data Dir", profileVal}},
		)
	} else {
		rows = append(rows,
			modalBodyRow{kind: modalRowStatusSingle, left: statusField{"Transport", transportVal}},
			modalBodyRow{kind: modalRowStatusSingle, left: statusField{"Codec", codecVal}},
			modalBodyRow{kind: modalRowStatusSingle, left: statusField{"Bitrate", bitrateVal}},
			modalBodyRow{kind: modalRowStatusSingle, left: statusField{"Canvas", canvasVal}},
			modalBodyRow{kind: modalRowStatusSingle, left: statusField{"Viewport", viewportVal}},
			modalBodyRow{kind: modalRowStatusSingle, left: statusField{"Graphics", graphicsVal}},
			modalBodyRow{kind: modalRowStatusSingle, left: statusField{"Workspace", workspaceVal}},
			modalBodyRow{kind: modalRowStatusSingle, left: statusField{"CDP Proxy", cdpVal}},
			modalBodyRow{kind: modalRowStatusSingle, left: statusField{"Data Dir", profileVal}},
		)
	}

	if len(m.items) > 0 {
		rows = append(rows, modalBodyRow{kind: modalRowDivider, title: "Preferences"})
		for i := range m.items {
			rows = append(rows, modalBodyRow{kind: modalRowItem, itemIdx: i})
		}
	}
	rows = append(rows, modalBodyRow{kind: modalRowFooter})
	return rows
}
