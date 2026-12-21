package plugin

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	markerStartTag = ">>> termcast-browser >>>"
	markerEndTag   = "<<< termcast-browser <<<"
)

type MarkerEdit struct {
	Content string
	Changed bool
}

type markerRange struct {
	found      bool
	startIdx   int
	endLineEnd int
}

func markerLines(commentPrefix string) (string, string) {
	prefix := strings.TrimSpace(commentPrefix)
	return prefix + " " + markerStartTag, prefix + " " + markerEndTag
}

func HasMarkerBlock(content, commentPrefix string) bool {
	rng, err := locateMarkerRange(content, commentPrefix)
	return err == nil && rng.found
}

func UpsertMarkerBlock(existing, commentPrefix, body string) (MarkerEdit, error) {
	rng, err := locateMarkerRange(existing, commentPrefix)
	if err != nil {
		return MarkerEdit{}, err
	}
	block := buildMarkerBlock(commentPrefix, body)

	if rng.found {
		updated := existing[:rng.startIdx] + block + existing[rng.endLineEnd:]
		return MarkerEdit{Content: updated, Changed: updated != existing}, nil
	}
	updated := appendMarkerBlock(existing, block)
	return MarkerEdit{Content: updated, Changed: updated != existing}, nil
}

func RemoveMarkerBlock(existing, commentPrefix string) (MarkerEdit, error) {
	rng, err := locateMarkerRange(existing, commentPrefix)
	if err != nil {
		return MarkerEdit{}, err
	}
	if !rng.found {
		return MarkerEdit{Content: existing, Changed: false}, nil
	}
	before := existing[:rng.startIdx]
	after := existing[rng.endLineEnd:]
	updated := joinAfterRemoval(before, after)
	return MarkerEdit{Content: updated, Changed: updated != existing}, nil
}

func ApplyConfigEdit(path, updated string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", fmt.Errorf("plugin: create config dir: %w", err)
	}
	mode := os.FileMode(0o644)
	backupPath := ""
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
		backupPath, err = createBackup(path)
		if err != nil {
			return "", err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("plugin: stat config %s: %w", path, err)
	}
	if err := writeFileAtomic(path, []byte(updated), mode); err != nil {
		return "", err
	}
	return backupPath, nil
}

func RemoveOrWriteConfig(path, updated string) (string, error) {
	if strings.TrimSpace(updated) == "" {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("plugin: remove empty config %s: %w", path, err)
		}
		return "", nil
	}
	return ApplyConfigEdit(path, updated)
}

func readOptionalFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("plugin: read %s: %w", path, err)
	}
	return string(data), nil
}

func FormatDryRunPreview(path, before, after string) string {
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "--- %s (current)\n+++ %s (planned)\n", path, path)
	if before == after {
		b.WriteString("(no changes)\n")
		return b.String()
	}
	if before != "" {
		for line := range strings.SplitSeq(strings.TrimSuffix(before, "\n"), "\n") {
			_, _ = fmt.Fprintf(&b, "-%s\n", line)
		}
	}
	if after != "" {
		for line := range strings.SplitSeq(strings.TrimSuffix(after, "\n"), "\n") {
			_, _ = fmt.Fprintf(&b, "+%s\n", line)
		}
	}
	return b.String()
}

func locateMarkerRange(content, commentPrefix string) (markerRange, error) {
	startLine, endLine := markerLines(commentPrefix)
	startIdx := findLineIndex(content, startLine)
	endIdx := findLineIndex(content, endLine)

	if startIdx == -1 && endIdx == -1 {
		return markerRange{}, nil
	}
	if startIdx == -1 || endIdx == -1 || endIdx < startIdx {
		return markerRange{}, fmt.Errorf("plugin: unbalanced termcast-browser markers (%q / %q)", startLine, endLine)
	}
	endLineEnd := endIdx + len(endLine)
	if endLineEnd < len(content) && content[endLineEnd] == '\r' {
		endLineEnd++
	}
	if endLineEnd < len(content) && content[endLineEnd] == '\n' {
		endLineEnd++
	}
	return markerRange{found: true, startIdx: startIdx, endLineEnd: endLineEnd}, nil
}

func findLineIndex(content, target string) int {
	offset := 0
	for offset <= len(content) {
		nl := strings.IndexByte(content[offset:], '\n')
		var line string
		var next int
		if nl == -1 {
			line = content[offset:]
			next = len(content) + 1
		} else {
			line = content[offset : offset+nl]
			next = offset + nl + 1
		}
		if strings.TrimRight(line, "\r") == target {
			return offset
		}
		offset = next
	}
	return -1
}

func buildMarkerBlock(commentPrefix, body string) string {
	startLine, endLine := markerLines(commentPrefix)
	trimmed := strings.Trim(body, "\r\n")
	if trimmed == "" {
		return startLine + "\n" + endLine + "\n"
	}
	return startLine + "\n" + trimmed + "\n" + endLine + "\n"
}

func appendMarkerBlock(existing, block string) string {
	if existing == "" {
		return block
	}
	if strings.HasSuffix(existing, "\n\n") {
		return existing + block
	}
	if strings.HasSuffix(existing, "\n") {
		return existing + "\n" + block
	}
	return existing + "\n\n" + block
}

func joinAfterRemoval(before, after string) string {
	if strings.TrimSpace(before) == "" && strings.TrimSpace(after) == "" {
		return ""
	}
	if after == "" {
		return strings.TrimRight(before, "\n") + "\n"
	}
	if before == "" {
		return strings.TrimLeft(after, "\n")
	}
	return strings.TrimRight(before, "\n") + "\n\n" + strings.TrimLeft(after, "\n")
}

func createBackup(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("plugin: read %s for backup: %w", path, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("plugin: stat %s for backup: %w", path, err)
	}
	base := fmt.Sprintf("%s.termcast-browser.bak.%s", path, time.Now().UTC().Format("20060102T150405"))
	backupPath := nextAvailablePath(base)
	if err := writeFileAtomic(backupPath, data, info.Mode().Perm()); err != nil {
		return "", fmt.Errorf("plugin: write backup %s: %w", backupPath, err)
	}
	return backupPath, nil
}

func nextAvailablePath(base string) string {
	if _, err := os.Stat(base); errors.Is(err, os.ErrNotExist) {
		return base
	}
	for i := 1; i < 1000; i++ {
		candidate := fmt.Sprintf("%s.%d", base, i)
		if _, err := os.Stat(candidate); errors.Is(err, os.ErrNotExist) {
			return candidate
		}
	}
	return fmt.Sprintf("%s.%d", base, time.Now().UnixNano())
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".termcast-plugin-*")
	if err != nil {
		return fmt.Errorf("plugin: create temp file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("plugin: write temp file: %w", err)
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("plugin: chmod temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("plugin: close temp file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("plugin: rename %s -> %s: %w", tmpName, path, err)
	}
	cleanup = false
	return nil
}
