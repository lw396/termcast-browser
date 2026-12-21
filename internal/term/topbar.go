package term

import (
	"bytes"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/lw396/termcast-browser/internal/protocol"
)

const (
	TopBarRows          = 2
	defaultTopBarWidth  = 80
	minTabDisplayWidth  = 10
	maxTabDisplayWidth  = 26
	maxWindowTitleWidth = 36
	row1SafeRightMargin = 16
	minWidthForSafeZone = 56
	backBtnLabel        = " ‹ "
	forwardBtnLabel     = " › "
	reloadBtnLabel      = " ↻ "
	newTabBtnLabel      = " + "
	cancelAddrLabel     = " Esc "
	settingsBtnLabel    = " ⚙ "
	defaultWindowTitle  = "termcast-browser"
	newTabTitle         = "New Tab"
	aboutBlankURL       = "about:blank"
	ansiReset           = "\x1b[0m"
)

type FocusMode uint8

const (
	FocusCanvas FocusMode = iota
	FocusAddressBar
	FocusSettings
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
	TopBarActionToggleSettings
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
	hitsDirty       bool
}

func NewTopBar(out io.Writer) *TopBar {
	return &TopBar{
		out:       out,
		theme:     DefaultTheme(),
		width:     defaultTopBarWidth,
		hitsDirty: true,
	}
}

func (b *TopBar) SetWidth(width int) {
	if width <= 0 {
		width = defaultTopBarWidth
	}
	b.mu.Lock()
	if b.width != width {
		b.width = width
		b.hitsDirty = true
	}
	b.mu.Unlock()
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
	b.hitsDirty = true
}

func (b *TopBar) ClearToast() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.toastText = ""
	b.toastAlert = false
	b.hitsDirty = true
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
	b.hitsDirty = true
}

func (b *TopBar) Focus() FocusMode {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.focus
}

func (b *TopBar) SetFocus(mode FocusMode) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.setFocusLocked(mode)
}

func (b *TopBar) setFocusLocked(mode FocusMode) {
	b.focus = mode
	b.hitsDirty = true
	if mode == FocusAddressBar {
		b.syncEditFromFocusedLocked()
		b.selectedAll = len(b.editBuf) > 0
		return
	}
	b.selectedAll = false
	b.syncEditFromFocusedLocked()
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

func (b *TopBar) CursorSequence() string {
	b.mu.Lock()
	focus := b.focus
	col := b.cursorCol
	b.mu.Unlock()

	if focus != FocusAddressBar || col <= 0 {
		return ""
	}
	return fmt.Sprintf("\x1b[2;%dH%s", col, showCursor)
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
		if target == "" {
			b.setFocusLocked(FocusCanvas)
			return AddressKeyResult{Canceled: true}
		}
		b.pendingPageID = b.state.FocusedPageID
		b.pendingFromURL = b.rawFocusedPageURLLocked()
		b.pendingURL = target
		b.setFocusLocked(FocusCanvas)
		return AddressKeyResult{SubmitURL: target, Submitted: true}
	case "Escape":
		b.setFocusLocked(FocusCanvas)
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

	if b.hitsDirty {
		var discard bytes.Buffer
		b.renderLayoutLocked(&discard, max(b.width, 1))
	}
	for _, h := range b.hits {
		if h.row == row && col >= h.startCol && col <= h.endCol {
			return h.action
		}
	}
	return TopBarAction{}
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
	if page, ok := b.state.FocusedPage(); ok {
		return page.URL
	}
	return ""
}

func (b *TopBar) addHitLocked(h hitRegion) {
	if h.endCol < h.startCol {
		return
	}
	b.hits = append(b.hits, h)
}
