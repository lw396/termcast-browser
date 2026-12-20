//go:build linux

package e2e

import (
	"context"
	"fmt"
	"image"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
)

func TestE2EClipboardPasteAndRemoteCopyOverPTY(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
	defer cancel()

	page := NewClipboardPage(t)
	h := NewHarness(t, testBinaryPath)
	h.StartServeReady(t, ctx, "--initial-url", page.URL, "--codec", "vp8")

	viewer, err := h.StartAttach(ctx, pty.Winsize{Cols: 80, Rows: 24, X: 800, Y: 480}, "--codec", "vp8")
	if err != nil {
		t.Fatalf("StartAttach() error = %v", err)
	}
	defer viewer.Close()

	waitForRawMode(t, viewer)
	page.WaitFor(t, 10*time.Second, func(s ClipboardState) bool {
		return s.InnerWidth == 800 && s.InnerHeight == 440
	})
	waitForKittyDimensions(t, viewer, image.Pt(800, 440))

	verifyBracketedPasteIntoDOM(t, viewer, page)
	verifyRemoteCtrlCCopyToOSC52(t, viewer, page)
	verifyRemoteButtonCopyToOSC52(t, viewer)
	verifyEmptyCtrlCPreservesQuitHint(t, viewer, page)

	if _, err := viewer.Write([]byte("\x1b[113;5u")); err != nil {
		t.Fatalf("Write(Ctrl+Q) error = %v", err)
	}
	waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
	defer waitCancel()
	if err := viewer.Wait(waitCtx); err != nil {
		t.Fatalf("viewer exit on Ctrl+Q error = %v", err)
	}
	restored, err := ReadPTYTermios(viewer)
	if err != nil || !restored.IsCanonicalEcho() {
		t.Fatalf("PTY termios not restored after Ctrl+Q exit: %+v, err=%v", restored, err)
	}
}

func verifyBracketedPasteIntoDOM(t *testing.T, viewer *PTYProcess, page *ClipboardPage) {
	t.Helper()
	writeSGRClick(t, viewer, image.Pt(10, 5))
	page.WaitFor(t, 5*time.Second, func(s ClipboardState) bool { return s.Focused })

	wantPaste := "第一行 hello\n第二行 <>&\"'\\!@#\nline 3"
	if _, err := viewer.Write([]byte("\x1b[200~" + wantPaste + "\x1b[201~")); err != nil {
		t.Fatalf("Write(bracketed paste) error = %v", err)
	}
	page.WaitFor(t, 5*time.Second, func(s ClipboardState) bool { return s.Text == wantPaste })
}

func verifyRemoteCtrlCCopyToOSC52(t *testing.T, viewer *PTYProcess, page *ClipboardPage) {
	t.Helper()
	writeSGRClick(t, viewer, image.Pt(10, 12))
	page.WaitFor(t, 5*time.Second, func(s ClipboardState) bool { return s.Selected })

	offset := len(viewer.Output())
	if _, err := viewer.Write([]byte("\x1b[99;5u")); err != nil {
		t.Fatalf("Write(Ctrl+C copy) error = %v", err)
	}
	waitForOSC52AndCopiedToast(t, viewer, offset, "选中的文本 line & 1")

	time.Sleep(250 * time.Millisecond)
	if strings.Contains(viewer.Output()[offset:], "Ctrl+Q to quit") {
		t.Fatal("Ctrl+C selection copy unexpectedly showed Ctrl+Q to quit toast")
	}
}

func verifyRemoteButtonCopyToOSC52(t *testing.T, viewer *PTYProcess) {
	t.Helper()
	offset := len(viewer.Output())
	writeSGRClick(t, viewer, image.Pt(32, 12))
	waitForOSC52AndCopiedToast(t, viewer, offset, "按钮复制\nhello <>")
}

func verifyEmptyCtrlCPreservesQuitHint(t *testing.T, viewer *PTYProcess, page *ClipboardPage) {
	t.Helper()
	writeSGRClick(t, viewer, image.Pt(10, 16))
	page.WaitFor(t, 5*time.Second, func(s ClipboardState) bool { return !s.Selected })

	beforeCtrlC := page.Snapshot().CtrlCCount
	offset := len(viewer.Output())
	if _, err := viewer.Write([]byte("\x1b[99;5u")); err != nil {
		t.Fatalf("Write(Ctrl+C empty) error = %v", err)
	}
	page.WaitFor(t, 5*time.Second, func(s ClipboardState) bool { return s.CtrlCCount > beforeCtrlC })

	waitForCondition(t, 5*time.Second, func() error {
		tail := viewer.Output()[offset:]
		if !strings.Contains(tail, "Ctrl+Q to quit") {
			return fmt.Errorf("waiting for Ctrl+Q to quit toast in PTY output")
		}
		return nil
	})
	if payloads := ExtractOSC52Payloads(viewer.Output()[offset:]); len(payloads) != 0 {
		t.Fatalf("empty-selection Ctrl+C unexpectedly emitted OSC 52 payloads: %q", payloads)
	}
}

func waitForOSC52AndCopiedToast(t *testing.T, viewer *PTYProcess, offset int, wantText string) {
	t.Helper()
	waitForCondition(t, 8*time.Second, func() error {
		tail := viewer.Output()[offset:]
		payloads := ExtractOSC52Payloads(tail)
		if !slices.Contains(payloads, wantText) {
			return fmt.Errorf("OSC 52 payloads %q missing %q", payloads, wantText)
		}
		if !strings.Contains(tail, "Copied") {
			return fmt.Errorf("PTY output missing Copied toast")
		}
		return nil
	})
}
