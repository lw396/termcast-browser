package term

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/lw396/termcast-browser/internal/protocol"
)

const (
	TopBarRows          = 2
	defaultTopBarWidth  = 80
	minTabDisplayWidth  = 10
	maxTabDisplayWidth  = 26
	row1SafeRightMargin = 16
	minWidthForSafeZone = 56
	backBtnLabel        = " ‹ "
	forwardBtnLabel     = " › "
	reloadBtnLabel      = " ↻ "
	newTabBtnLabel      = " + "
	cancelAddrLabel     = " Esc "
	ansiReset           = "\x1b[0m"
)

type FocusMode uint8

const (
	FocusCanvas FocusMode = iota
	FocusAddressBar
)

type TopBarActionKind uint8

const (
	TopBarActionNone TopBarActionKind = iota
	TopBarActionSelectTab
	TopBarActionCloseTab
	TopBarActionNewTab
	TopBarActionBack
	TopBarActionForward
	TopBarActionReload
	TopBarActionFocusAddress
	TopBarActionCancelAddress
	TopBarActionTogglePause
)

type TopBarAction struct {
	Kind   TopBarActionKind
	PageID string
	Space  string
}

type AddressKeyResult struct {
	SubmitURL string
	Submitted bool
	Canceled  bool
	Changed   bool
}

type hitRegion struct {
	row      int
	startCol int
	endCol   int
	action   TopBarAction
}

type TopBar struct {
	mu              sync.Mutex
	out             io.Writer
	theme           Theme
	focus           FocusMode
	state           protocol.WorkspaceState
	pendingPageID   string
	pendingFromURL  string
	pendingURL      string
	lastWindowTitle string
	editBuf         []rune
	cursor          int
	selectedAll     bool
	width           int
	cursorCol       int
	toastText       string
	toastAlert      bool
	hits            []hitRegion
}

func NewTopBar(out io.Writer) *TopBar {
	return &TopBar{
		out:   out,
		theme: DefaultTheme(),
		width: defaultTopBarWidth,
	}
}

func (b *TopBar) SetTheme(theme Theme) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.theme = theme
}

func (b *TopBar) SetToast(text string, alert bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.toastText = strings.TrimSpace(text)
	b.toastAlert = alert
}

func (b *TopBar) ClearToast() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.toastText = ""
	b.toastAlert = false
}

func (b *TopBar) Toast() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.toastText
}

func (b *TopBar) SetState(state protocol.WorkspaceState) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.state = protocol.WorkspaceState{
		FocusedPageID: state.FocusedPageID,
		Pages:         slices.Clone(state.Pages),
	}
	b.reconcilePendingURLLocked()
	if b.focus != FocusAddressBar {
		b.syncEditFromFocusedLocked()
	}
}

func (b *TopBar) SetPendingURL(targetURL string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.pendingPageID = b.state.FocusedPageID
	b.pendingFromURL = b.rawFocusedPageURLLocked()
	b.pendingURL = strings.TrimSpace(targetURL)
}

func (b *TopBar) Focus() FocusMode {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.focus
}

func (b *TopBar) SetFocus(mode FocusMode) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.focus = mode
	if mode == FocusAddressBar {
		b.syncEditFromFocusedLocked()
		b.selectedAll = len(b.editBuf) > 0
		return
	}
	b.selectedAll = false
	b.syncEditFromFocusedLocked()
}

func (b *TopBar) FocusedPageID() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state.FocusedPageID
}

func (b *TopBar) FocusedPage() (protocol.PageSummary, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.focusedPageLocked()
}

func (b *TopBar) IsSpacePaused(space string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, p := range b.state.Pages {
		if p.Kind == protocol.WorkspaceAgent && p.Space == space {
			return p.AgentPaused
		}
	}
	return false
}

func (b *TopBar) AdjacentPageID(delta int) string {
	b.mu.Lock()
	defer b.mu.Unlock()

	n := len(b.state.Pages)
	if n == 0 {
		return ""
	}
	idx := slices.IndexFunc(b.state.Pages, func(p protocol.PageSummary) bool {
		return p.PageID == b.state.FocusedPageID
	})
	if idx < 0 {
		return b.state.Pages[0].PageID
	}
	next := (idx + delta%n + n) % n
	return b.state.Pages[next].PageID
}

func (b *TopBar) EditText() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.editBuf)
}

func (b *TopBar) InsertText(text string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.insertTextLocked(text)
}

func (b *TopBar) HandleAddressKey(evt protocol.KeyEvent) AddressKeyResult {
	if evt.Action == protocol.KeyUp {
		return AddressKeyResult{}
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	switch evt.Key {
	case "Enter":
		target := normalizeAddressURL(string(b.editBuf))
		b.selectedAll = false
		if target == "" {
			b.syncEditFromFocusedLocked()
			return AddressKeyResult{Canceled: true}
		}
		return AddressKeyResult{SubmitURL: target, Submitted: true}
	case "Escape":
		b.selectedAll = false
		b.syncEditFromFocusedLocked()
		return AddressKeyResult{Canceled: true}
	}

	if b.handleAddressEditControlLocked(evt) {
		return AddressKeyResult{Changed: true}
	}
	if evt.Text != "" && evt.Modifiers&(protocol.ModCtrl|protocol.ModAlt|protocol.ModMeta) == 0 {
		if b.insertTextLocked(evt.Text) {
			return AddressKeyResult{Changed: true}
		}
	}
	return AddressKeyResult{}
}

func (b *TopBar) HitTest(col, row int) TopBarAction {
	if row < 1 || row > TopBarRows || col < 1 {
		return TopBarAction{}
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	if len(b.hits) == 0 {
		var discard bytes.Buffer
		b.renderIntoLocked(&discard, max(b.width, 20))
	}
	for _, h := range b.hits {
		if h.row == row && col >= h.startCol && col <= h.endCol {
			return h.action
		}
	}
	return TopBarAction{}
}

func (b *TopBar) Render(width int) error {
	if b.out == nil {
		return errors.New("term: topbar output is nil")
	}
	if width <= 0 {
		width = defaultTopBarWidth
	}

	b.mu.Lock()
	b.width = width
	var buf bytes.Buffer
	b.renderIntoLocked(&buf, width)
	out := b.out
	b.mu.Unlock()

	_, err := out.Write(buf.Bytes())
	return err
}

func (b *TopBar) PlaceCursor() error {
	b.mu.Lock()
	focus := b.focus
	col := b.cursorCol
	out := b.out
	b.mu.Unlock()

	if focus != FocusAddressBar || out == nil || col <= 0 {
		return nil
	}
	_, err := fmt.Fprintf(out, "\x1b[2;%dH%s", col, showCursor)
	return err
}

func (b *TopBar) renderIntoLocked(buf *bytes.Buffer, width int) {
	b.hits = b.hits[:0]
	b.cursorCol = 0

	buf.WriteString(syncOutputBegin)
	b.writeWindowTitleLocked(buf)
	b.renderTabRowLocked(buf, width)
	b.renderNavAddressRowLocked(buf, width)
	if b.focus == FocusAddressBar && b.cursorCol > 0 {
		fmt.Fprintf(buf, "\x1b[2;%dH%s", b.cursorCol, showCursor)
	} else {
		buf.WriteString(hideCursor)
	}
	buf.WriteString(syncOutputEnd)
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
	if page, ok := b.focusedPageLocked(); ok {
		raw := cmp.Or(strings.TrimSpace(page.Title), shortURLTitle(b.focusedPageURLLocked()), "termcast-browser")
		return sanitizeWindowTitle(raw)
	}
	return "termcast-browser"
}

type navRowWriter struct {
	buf   *bytes.Buffer
	row   int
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

type pauseBadge struct {
	label string
	style string
	space string
}

func (b *TopBar) renderTabRowLocked(buf *bytes.Buffer, width int) {
	buf.WriteString("\x1b[1;1H")
	buf.WriteString(b.theme.BarStyle(b.theme.Muted, false))

	newBtnW := displayWidth(newTabBtnLabel)
	safeEnd := row1ContentLimit(width)
	col := 1

	pages := b.state.Pages
	if len(pages) == 0 {
		col = b.renderPlaceholderTabLocked(buf, safeEnd-newBtnW)
	} else {
		col = b.renderTabsLocked(buf, pages, safeEnd-newBtnW)
	}

	if col-1+newBtnW <= width {
		buf.WriteString(b.theme.BarStyle(b.theme.Muted, false))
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
		buf.WriteString(b.theme.BarStyle(b.theme.Muted, false))
		writeSpaces(buf, width-col+1)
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
	text := truncateDisplay("New Tab", max(1, tabW-2))
	buf.WriteString(b.theme.BarStyle(b.theme.Muted, false))
	buf.WriteByte(' ')
	buf.WriteString(text)
	if pad := tabW - 1 - displayWidth(text); pad > 0 {
		writeSpaces(buf, pad)
	}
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
	buf.WriteString(b.theme.BarStyle(b.theme.Muted, false))

	row := &navRowWriter{buf: buf, row: 2, col: 1, width: width}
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
		row.buf.WriteString(b.theme.BarStyle(b.theme.Muted, false))
		row.buf.WriteByte(' ')
		row.col++
	}
}

func (b *TopBar) renderNavButtonLocked(row *navRowWriter, spec navButtonSpec) {
	w := displayWidth(spec.label)
	if row.col-1+w > row.width {
		return
	}
	row.buf.WriteString(b.theme.BarStyle(b.theme.Muted, false))
	row.buf.WriteString(spec.label)
	b.addHitLocked(hitRegion{
		row:      row.row,
		startCol: row.col,
		endCol:   row.col + w - 1,
		action:   TopBarAction{Kind: spec.kind},
	})
	row.col += w
}

func (b *TopBar) renderAddressEditModeLocked(buf *bytes.Buffer, startCol, width int) {
	avail := width - startCol
	toast := b.toastPillLocked()
	toastW := displayWidth(toast.label)
	cancelW := displayWidth(cancelAddrLabel)

	showCancel := avail >= cancelW+8
	showToast := toast.label != "" && avail >= toastW+cancelW+10
	rightW := 0
	if showToast {
		rightW += toastW + 1
	}
	if showCancel {
		rightW += cancelW + 1
	}

	addrEnd := width - rightW
	b.renderAddressEditFieldLocked(buf, startCol, addrEnd)
	if showToast {
		b.writeToastPillLocked(buf, toast)
	}
	if !showCancel {
		return
	}

	buf.WriteString(b.theme.BarStyle(b.theme.Muted, false))
	buf.WriteByte(' ')
	cancelStart := width - cancelW + 1
	buf.WriteString(cancelAddrLabel)
	b.addHitLocked(hitRegion{
		row:      2,
		startCol: cancelStart,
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
	buf.WriteByte(' ')
	buf.WriteString(visible)
	if pad := fieldW - 1 - displayWidth(visible); pad > 0 {
		writeSpaces(buf, pad)
	}
	b.cursorCol = min(endCol, startCol+1+cursorOffset)
}

type toastPill struct {
	label string
	style string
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
	buf.WriteString(b.theme.BarStyle(b.theme.Muted, false))
	buf.WriteByte(' ')
	buf.WriteString(toast.style)
	buf.WriteString(toast.label)
}

func (b *TopBar) renderAddressBrowseModeLocked(buf *bytes.Buffer, startCol, width int) {
	avail := width - startCol
	toast := b.toastPillLocked()
	badge := b.agentPauseBadgeLocked()

	toastW := displayWidth(toast.label)
	badgeW := displayWidth(badge.label)
	showToast := toast.label != "" && avail >= toastW+8
	showBadge := badge.label != "" && avail >= badgeW+8
	if showToast && showBadge && avail < toastW+badgeW+10 {
		showBadge = false
	}

	rightW := 0
	if showToast {
		rightW += toastW + 1
	}
	if showBadge {
		rightW += badgeW + 1
	}

	addrEnd := width - rightW
	b.renderAddressBrowseFieldLocked(buf, startCol, addrEnd)
	if showToast {
		b.writeToastPillLocked(buf, toast)
	}
	if !showBadge {
		return
	}

	buf.WriteString(b.theme.BarStyle(b.theme.Muted, false))
	buf.WriteByte(' ')
	badgeStart := width - badgeW + 1
	buf.WriteString(badge.style)
	buf.WriteString(badge.label)
	b.addHitLocked(hitRegion{
		row:      2,
		startCol: badgeStart,
		endCol:   width,
		action:   TopBarAction{Kind: TopBarActionTogglePause, Space: badge.space},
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
	if displayText == "" || displayText == "about:blank" {
		displayText = "about:blank"
		fg = b.theme.Muted
	}

	buf.WriteString(b.theme.FillStyle(fg, b.theme.FieldBG, false))
	visible := truncateDisplay(displayText, max(1, fieldW-2))
	buf.WriteByte(' ')
	buf.WriteString(visible)
	if pad := fieldW - 1 - displayWidth(visible); pad > 0 {
		writeSpaces(buf, pad)
	}
}

func (b *TopBar) writeTabDividerLocked(buf *bytes.Buffer, adjacentActive bool) {
	buf.WriteString(b.theme.BarStyle(b.theme.Subtle, false))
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
	truncated := truncateDisplay(b.pageLabelLocked(page), max(1, span.width-2-dotW-closeW))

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

type tabTailSpec struct {
	page     protocol.PageSummary
	span     tabRenderSpan
	used     int
	active   bool
	hasClose bool
}

func (b *TopBar) finishTabTailLocked(buf *bytes.Buffer, spec tabTailSpec) int {
	if !spec.hasClose {
		if spec.used < spec.span.width {
			writeSpaces(buf, spec.span.width-spec.used)
		}
		return spec.span.startCol + spec.span.width - 1
	}
	pad := max(1, spec.span.width-spec.used-2)
	writeSpaces(buf, pad)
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
	return b.theme.BarStyle(b.theme.Muted, false)
}

func (b *TopBar) tabDotStyle(color RGB, active bool) string {
	if active {
		return b.theme.FillStyle(color, b.theme.SurfaceActive, false)
	}
	return b.theme.BarStyle(color, false)
}

func (b *TopBar) tabCloseStyle(active bool) string {
	if active {
		return b.theme.FillStyle(b.theme.Muted, b.theme.SurfaceActive, false)
	}
	return b.theme.BarStyle(b.theme.Subtle, false)
}

func (b *TopBar) pageLabelLocked(page protocol.PageSummary) string {
	title := strings.TrimSpace(page.Title)
	if b.pendingURL != "" && page.PageID == b.pendingPageID {
		title = cmp.Or(shortURLTitle(b.pendingURL), b.pendingURL)
	}
	if title == "" {
		title = shortURLTitle(page.URL)
	}
	title = cmp.Or(title, "New Tab")
	if page.Kind != protocol.WorkspaceAgent {
		return title
	}
	space := cmp.Or(page.Space, "agent")
	return fmt.Sprintf("%s · %s", space, title)
}

func (b *TopBar) handleAddressEditControlLocked(evt protocol.KeyEvent) bool {
	if evt.Modifiers&protocol.ModCtrl != 0 {
		return b.handleAddressCtrlLocked(evt.Key)
	}
	switch evt.Key {
	case "Backspace":
		return b.backspaceLocked()
	case "Delete":
		return b.deleteForwardLocked()
	case "ArrowLeft":
		b.selectedAll = false
		if b.cursor > 0 {
			b.cursor--
		}
		return true
	case "ArrowRight":
		b.selectedAll = false
		if b.cursor < len(b.editBuf) {
			b.cursor++
		}
		return true
	case "Home":
		b.selectedAll = false
		b.cursor = 0
		return true
	case "End":
		b.selectedAll = false
		b.cursor = len(b.editBuf)
		return true
	default:
		return false
	}
}

func (b *TopBar) handleAddressCtrlLocked(key string) bool {
	switch strings.ToLower(key) {
	case "a":
		b.selectedAll = false
		b.cursor = 0
		return true
	case "e":
		b.selectedAll = false
		b.cursor = len(b.editBuf)
		return true
	case "u":
		b.selectedAll = false
		b.editBuf = b.editBuf[:0]
		b.cursor = 0
		return true
	case "k":
		b.selectedAll = false
		b.editBuf = b.editBuf[:b.cursor]
		return true
	case "w":
		b.selectedAll = false
		b.deleteWordBackLocked()
		return true
	default:
		return false
	}
}

func (b *TopBar) insertTextLocked(text string) bool {
	cleaned := filterPrintableRunes(text)
	if len(cleaned) == 0 {
		return false
	}
	if b.selectedAll {
		b.editBuf = append(b.editBuf[:0], cleaned...)
		b.cursor = len(b.editBuf)
		b.selectedAll = false
		return true
	}
	b.editBuf = slices.Insert(b.editBuf, b.cursor, cleaned...)
	b.cursor += len(cleaned)
	return true
}

func (b *TopBar) backspaceLocked() bool {
	if b.selectedAll {
		b.editBuf = b.editBuf[:0]
		b.cursor = 0
		b.selectedAll = false
		return true
	}
	if b.cursor <= 0 {
		return false
	}
	b.editBuf = slices.Delete(b.editBuf, b.cursor-1, b.cursor)
	b.cursor--
	return true
}

func (b *TopBar) deleteForwardLocked() bool {
	if b.selectedAll {
		b.editBuf = b.editBuf[:0]
		b.cursor = 0
		b.selectedAll = false
		return true
	}
	if b.cursor >= len(b.editBuf) {
		return false
	}
	b.editBuf = slices.Delete(b.editBuf, b.cursor, b.cursor+1)
	return true
}

func (b *TopBar) deleteWordBackLocked() {
	if b.cursor <= 0 {
		return
	}
	start := b.cursor
	for start > 0 && b.editBuf[start-1] == ' ' {
		start--
	}
	for start > 0 && b.editBuf[start-1] != ' ' && b.editBuf[start-1] != '/' {
		start--
	}
	b.editBuf = slices.Delete(b.editBuf, start, b.cursor)
	b.cursor = start
}

func (b *TopBar) syncEditFromFocusedLocked() {
	b.editBuf = []rune(b.focusedPageURLLocked())
	b.cursor = len(b.editBuf)
}

func (b *TopBar) reconcilePendingURLLocked() {
	if b.pendingURL == "" {
		return
	}
	if b.state.FocusedPageID != b.pendingPageID {
		b.clearPendingURLLocked()
		return
	}
	if b.rawFocusedPageURLLocked() != b.pendingFromURL {
		b.clearPendingURLLocked()
	}
}

func (b *TopBar) clearPendingURLLocked() {
	b.pendingPageID = ""
	b.pendingFromURL = ""
	b.pendingURL = ""
}

func (b *TopBar) focusedPageURLLocked() string {
	if b.pendingURL != "" && b.state.FocusedPageID == b.pendingPageID {
		return b.pendingURL
	}
	return b.rawFocusedPageURLLocked()
}

func (b *TopBar) rawFocusedPageURLLocked() string {
	if page, ok := b.focusedPageLocked(); ok {
		return page.URL
	}
	return ""
}

func (b *TopBar) focusedPageLocked() (protocol.PageSummary, bool) {
	idx := slices.IndexFunc(b.state.Pages, func(p protocol.PageSummary) bool {
		return p.PageID == b.state.FocusedPageID
	})
	if idx < 0 {
		return protocol.PageSummary{}, false
	}
	return b.state.Pages[idx], true
}

func (b *TopBar) agentPauseBadgeLocked() pauseBadge {
	page, ok := b.focusedPageLocked()
	if !ok || page.Kind != protocol.WorkspaceAgent {
		return pauseBadge{}
	}
	space := cmp.Or(page.Space, "agent")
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

func (b *TopBar) addHitLocked(h hitRegion) {
	if h.endCol < h.startCol {
		return
	}
	b.hits = append(b.hits, h)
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

func sanitizeWindowTitle(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	return cmp.Or(strings.TrimSpace(b.String()), "termcast-browser")
}

func shortURLTitle(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "about:blank" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	if u.Path != "" && u.Path != "/" {
		return u.Host + u.Path
	}
	return u.Host
}

func computePerTabWidth(count, budget int) int {
	if count <= 0 || budget <= 0 {
		return maxTabDisplayWidth
	}
	avail := (budget - (count - 1)) / count
	return max(minTabDisplayWidth, min(maxTabDisplayWidth, avail))
}

func normalizeAddressURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		return s
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "about:") || strings.HasPrefix(lower, "data:") || strings.HasPrefix(lower, "file:") {
		return s
	}
	if isLocalHostLike(lower) {
		return "http://" + s
	}
	return "https://" + s
}

func isLocalHostLike(lower string) bool {
	return strings.HasPrefix(lower, "localhost") ||
		strings.HasPrefix(lower, "127.") ||
		strings.HasPrefix(lower, "[::1]")
}

func sliceAddressWindow(runes []rune, cursor, maxW int) (string, int) {
	cursor = max(0, min(cursor, len(runes)))
	prefixW := runesDisplayWidth(runes[:cursor])
	start := 0
	for prefixW > maxW-1 && start < cursor {
		prefixW -= runeDisplayWidth(runes[start])
		start++
	}

	var out strings.Builder
	used := 0
	cursorOffset := 0
	for i := start; i < len(runes); i++ {
		if i == cursor {
			cursorOffset = used
		}
		rw := runeDisplayWidth(runes[i])
		if used+rw > maxW {
			break
		}
		out.WriteRune(runes[i])
		used += rw
	}
	if cursor >= len(runes) {
		cursorOffset = min(used, maxW)
	}
	return out.String(), cursorOffset
}

func filterPrintableRunes(text string) []rune {
	var out []rune
	for _, r := range text {
		if r == '\r' || r == '\n' || r == '\t' || unicode.IsControl(r) {
			continue
		}
		out = append(out, r)
	}
	return out
}

func truncateDisplay(s string, maxW int) string {
	if maxW <= 0 {
		return ""
	}
	if displayWidth(s) <= maxW {
		return s
	}
	var b strings.Builder
	used := 0
	limit := max(0, maxW-1)
	for _, r := range s {
		rw := runeDisplayWidth(r)
		if used+rw > limit {
			break
		}
		b.WriteRune(r)
		used += rw
	}
	if maxW >= 1 {
		b.WriteRune('…')
	}
	return b.String()
}

func displayWidth(s string) int {
	w := 0
	for _, r := range s {
		w += runeDisplayWidth(r)
	}
	return w
}

func runesDisplayWidth(rs []rune) int {
	w := 0
	for _, r := range rs {
		w += runeDisplayWidth(r)
	}
	return w
}

func runeDisplayWidth(r rune) int {
	if r == 0 || unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || unicode.Is(unicode.Cf, r) {
		return 0
	}
	if isWideRune(r) {
		return 2
	}
	return 1
}

func isWideRune(r rune) bool {
	return (r >= 0x1100 && r <= 0x115F) ||
		(r >= 0x2E80 && r <= 0xA4CF && r != 0x303F) ||
		(r >= 0xAC00 && r <= 0xD7A3) ||
		(r >= 0xF900 && r <= 0xFAFF) ||
		(r >= 0xFE10 && r <= 0xFE19) ||
		(r >= 0xFE30 && r <= 0xFE6F) ||
		(r >= 0xFF00 && r <= 0xFF60) ||
		(r >= 0xFFE0 && r <= 0xFFE6) ||
		(r >= 0x1F300 && r <= 0x1FAFF) ||
		(r >= 0x20000 && r <= 0x3FFFD)
}

func writeSpaces(buf *bytes.Buffer, n int) {
	for range n {
		buf.WriteByte(' ')
	}
}
