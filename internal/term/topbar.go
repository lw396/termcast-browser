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
	TopBarRows         = 2
	defaultTopBarWidth = 80
	minTabDisplayWidth = 10
	maxTabDisplayWidth = 28
	newTabBtnLabel     = " + "
	backBtnLabel       = " < "
	forwardBtnLabel    = " > "
	reloadBtnLabel     = " R "
)

const (
	ansiReset         = "\x1b[0m"
	ansiRow1BarBg     = "\x1b[0;38;5;252;48;5;236m"
	ansiTabActive     = "\x1b[1;97;44m"
	ansiTabInactive   = "\x1b[0;38;5;250;48;5;238m"
	ansiTabAgent      = "\x1b[0;38;5;222;48;5;238m"
	ansiTabAgentFocus = "\x1b[1;30;43m"
	ansiNewTabBtn     = "\x1b[0;38;5;255;48;5;240m"
	ansiRow2BarBg     = "\x1b[0;38;5;252;48;5;235m"
	ansiNavBtn        = "\x1b[0;38;5;255;48;5;239m"
	ansiAddrIdle      = "\x1b[0;38;5;252;48;5;238m"
	ansiAddrFocused   = "\x1b[0;30;47m"
	ansiAddrSelected  = "\x1b[0;97;44m"
	ansiBadgeLive     = "\x1b[1;30;42m"
	ansiBadgePaused   = "\x1b[1;97;41m"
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
	focus           FocusMode
	state           protocol.WorkspaceState
	pendingPageID   string
	pendingFromURL  string
	pendingURL      string
	editBuf         []rune
	cursor          int
	selectedAll     bool
	width           int
	cursorCol       int
	hits            []hitRegion
}

func NewTopBar(out io.Writer) *TopBar {
	return &TopBar{
		out:   out,
		width: defaultTopBarWidth,
	}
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
	buf.WriteString(syncOutputBegin)
	b.renderRow1Locked(buf, width)
	b.renderRow2Locked(buf, width)
	if b.focus == FocusAddressBar && b.cursorCol > 0 {
		fmt.Fprintf(buf, "\x1b[2;%dH%s", b.cursorCol, showCursor)
	} else {
		buf.WriteString(hideCursor)
	}
	buf.WriteString(syncOutputEnd)
}

type tabRenderSpan struct {
	startCol int
	width    int
}

type navRowWriter struct {
	buf   *bytes.Buffer
	col   int
	width int
}

type navButtonSpec struct {
	label string
	kind  TopBarActionKind
}

type pauseBadge struct {
	label string
	style string
	space string
}

func (b *TopBar) renderRow1Locked(buf *bytes.Buffer, width int) {
	buf.WriteString("\x1b[1;1H")
	buf.WriteString(ansiRow1BarBg)

	col := 1
	newBtnW := displayWidth(newTabBtnLabel)
	tabsBudget := max(0, width-newBtnW)
	perTabW := computePerTabWidth(len(b.state.Pages), tabsBudget)

	for _, page := range b.state.Pages {
		if col-1+minTabDisplayWidth > tabsBudget {
			break
		}
		tabW := min(perTabW, tabsBudget-(col-1))
		col = b.renderTabLocked(buf, page, tabRenderSpan{startCol: col, width: tabW})
		if col <= tabsBudget {
			buf.WriteString(ansiRow1BarBg)
			buf.WriteByte(' ')
			col++
		}
	}

	if col-1+newBtnW <= width {
		buf.WriteString(ansiNewTabBtn)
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
		buf.WriteString(ansiRow1BarBg)
		writeSpaces(buf, width-col+1)
	}
	buf.WriteString(ansiReset)
}

func (b *TopBar) renderTabLocked(buf *bytes.Buffer, page protocol.PageSummary, span tabRenderSpan) int {
	active := page.PageID == b.state.FocusedPageID
	buf.WriteString(tabStyle(page, active))

	hasClose := page.Kind != protocol.WorkspaceAgent
	closeW := 0
	if hasClose {
		closeW = 2
	}

	label := formatTabLabel(page)
	innerMax := max(1, span.width-2-closeW)
	truncated := truncateDisplay(label, innerMax)

	buf.WriteByte(' ')
	buf.WriteString(truncated)
	used := 1 + displayWidth(truncated)

	selectEnd := span.startCol + span.width - 1
	if hasClose {
		pad := max(1, span.width-used-closeW)
		writeSpaces(buf, pad)
		closeStart := span.startCol + used + pad
		buf.WriteString("× ")
		selectEnd = closeStart - 1
		b.addHitLocked(hitRegion{
			row:      1,
			startCol: closeStart,
			endCol:   span.startCol + span.width - 1,
			action:   TopBarAction{Kind: TopBarActionCloseTab, PageID: page.PageID},
		})
	} else if used < span.width {
		writeSpaces(buf, span.width-used)
	}

	b.addHitLocked(hitRegion{
		row:      1,
		startCol: span.startCol,
		endCol:   max(span.startCol, selectEnd),
		action:   TopBarAction{Kind: TopBarActionSelectTab, PageID: page.PageID},
	})
	return span.startCol + span.width
}

func (b *TopBar) renderRow2Locked(buf *bytes.Buffer, width int) {
	buf.WriteString("\x1b[2;1H")
	buf.WriteString(ansiRow2BarBg)

	row := &navRowWriter{buf: buf, col: 1, width: width}
	b.renderNavButtonLocked(row, navButtonSpec{label: backBtnLabel, kind: TopBarActionBack})
	b.renderNavSpacerLocked(row)
	b.renderNavButtonLocked(row, navButtonSpec{label: forwardBtnLabel, kind: TopBarActionForward})
	b.renderNavSpacerLocked(row)
	b.renderNavButtonLocked(row, navButtonSpec{label: reloadBtnLabel, kind: TopBarActionReload})
	b.renderNavSpacerLocked(row)

	badge := b.agentPauseBadgeLocked()
	badgeW := 0
	if badge.label != "" && row.col+displayWidth(badge.label)+4 <= width {
		badgeW = displayWidth(badge.label) + 1
	}

	addrEnd := width - badgeW
	b.renderAddressFieldLocked(buf, row.col, addrEnd)

	if badgeW > 0 {
		buf.WriteString(ansiRow2BarBg)
		buf.WriteByte(' ')
		badgeCol := addrEnd + 2
		buf.WriteString(badge.style)
		buf.WriteString(badge.label)
		b.addHitLocked(hitRegion{
			row:      2,
			startCol: badgeCol,
			endCol:   width,
			action:   TopBarAction{Kind: TopBarActionTogglePause, Space: badge.space},
		})
	}
	buf.WriteString(ansiReset)
}

func (b *TopBar) renderNavButtonLocked(row *navRowWriter, spec navButtonSpec) {
	w := displayWidth(spec.label)
	if row.col-1+w > row.width {
		return
	}
	row.buf.WriteString(ansiNavBtn)
	row.buf.WriteString(spec.label)
	b.addHitLocked(hitRegion{
		row:      2,
		startCol: row.col,
		endCol:   row.col + w - 1,
		action:   TopBarAction{Kind: spec.kind},
	})
	row.col += w
}

func (b *TopBar) renderNavSpacerLocked(row *navRowWriter) {
	if row.col > row.width {
		return
	}
	row.buf.WriteString(ansiRow2BarBg)
	row.buf.WriteByte(' ')
	row.col++
}

func (b *TopBar) renderAddressFieldLocked(buf *bytes.Buffer, startCol, endCol int) {
	fieldW := endCol - startCol + 1
	if fieldW <= 0 {
		b.cursorCol = 0
		return
	}

	b.addHitLocked(hitRegion{
		row:      2,
		startCol: startCol,
		endCol:   endCol,
		action:   TopBarAction{Kind: TopBarActionFocusAddress},
	})
	style := ansiAddrIdle
	if b.focus == FocusAddressBar {
		style = ansiAddrFocused
		if b.selectedAll {
			style = ansiAddrSelected
		}
	}
	buf.WriteString(style)

	textRunes := b.editBuf
	cursor := b.cursor
	if b.focus != FocusAddressBar {
		textRunes = []rune(b.focusedPageURLLocked())
		cursor = len(textRunes)
	}

	innerW := max(1, fieldW-2)
	visible, cursorOffset := sliceAddressWindow(textRunes, cursor, innerW)
	buf.WriteByte(' ')
	buf.WriteString(visible)
	pad := fieldW - 1 - displayWidth(visible)
	if pad > 0 {
		writeSpaces(buf, pad)
	}

	b.cursorCol = min(endCol, startCol+1+cursorOffset)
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
			return true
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
			label: fmt.Sprintf(" [%s:PAUSED] ", space),
			style: ansiBadgePaused,
			space: space,
		}
	}
	return pauseBadge{
		label: fmt.Sprintf(" [%s:LIVE] ", space),
		style: ansiBadgeLive,
		space: space,
	}
}

func (b *TopBar) addHitLocked(h hitRegion) {
	if h.endCol < h.startCol {
		return
	}
	b.hits = append(b.hits, h)
}

func tabStyle(page protocol.PageSummary, active bool) string {
	if page.Kind == protocol.WorkspaceAgent {
		if active {
			return ansiTabAgentFocus
		}
		return ansiTabAgent
	}
	if active {
		return ansiTabActive
	}
	return ansiTabInactive
}

func formatTabLabel(page protocol.PageSummary) string {
	title := strings.TrimSpace(page.Title)
	if title == "" {
		title = shortURLTitle(page.URL)
	}
	title = cmp.Or(title, "New Tab")
	if page.Kind != protocol.WorkspaceAgent {
		return title
	}
	space := cmp.Or(page.Space, "agent")
	if page.AgentPaused {
		return fmt.Sprintf("[%s] [P] %s", space, title)
	}
	return fmt.Sprintf("[%s] %s", space, title)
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
