package term

import (
	"cmp"
	"fmt"
	"net/url"
	"strings"
	"unicode"

	"github.com/lw396/termcast-browser/internal/protocol"
)

func formatPageLabel(page protocol.PageSummary, pendingPageID, pendingURL string) string {
	title := strings.TrimSpace(page.Title)
	if pendingURL != "" && page.PageID == pendingPageID {
		title = cmp.Or(shortURLTitle(pendingURL), pendingURL)
	}
	if title == "" {
		title = shortURLTitle(page.URL)
	}
	title = cmp.Or(title, newTabTitle)
	if page.Kind != protocol.WorkspaceAgent {
		return title
	}
	return fmt.Sprintf("%s · %s", page.EffectiveSpace(), title)
}

func sanitizeWindowTitle(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	cleaned := cmp.Or(strings.TrimSpace(b.String()), defaultWindowTitle)
	return truncateDisplay(cleaned, maxWindowTitleWidth)
}

func shortURLTitle(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == aboutBlankURL {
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
	prefixW := displayWidth(string(runes[:cursor]))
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
	b.WriteRune('…')
	return b.String()
}

func displayWidth(s string) int {
	w := 0
	for _, r := range s {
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
