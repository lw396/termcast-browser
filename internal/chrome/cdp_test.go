package chrome_test

import (
	"context"
	"fmt"
	"image/color"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/protocol"
)

func TestClientConnectAndNavigateRealChromium(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome CDP test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!doctype html><html><body style="margin:0;background:#10c020;"></body></html>`))
	}))
	defer srv.Close()

	proc := chrome.NewProcess(chrome.ProcessConfig{
		UserDataDir:   filepath.Join(t.TempDir(), "profile"),
		InitialWidth:  320,
		InitialHeight: 240,
	})
	t.Cleanup(func() { _ = proc.Close() })
	if err := proc.Start(ctx); err != nil {
		t.Fatalf("proc.Start() error = %v", err)
	}

	client := chrome.NewClient(proc.CDPAddr())
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("client.Connect() error = %v", err)
	}
	if client.FocusedPageID() == "" {
		t.Fatal("FocusedPageID() is empty after Connect()")
	}

	if err := client.Navigate(ctx, srv.URL); err != nil {
		t.Fatalf("client.Navigate() error = %v", err)
	}

	frame := waitForColorFrame(t, ctx, func() (chrome.CapturedFrame, error) {
		return client.CaptureScreenshot(ctx)
	}, func(c color.RGBA) bool {
		return c.R < 60 && c.G > 150 && c.B < 80
	})
	if frame.Format != "rgba" || frame.Width <= 0 || frame.Height <= 0 {
		t.Fatalf("unexpected frame metadata: %dx%d format=%q", frame.Width, frame.Height, frame.Format)
	}
	if len(frame.Data) != frame.Width*frame.Height*4 {
		t.Fatalf("frame len = %d, want %d", len(frame.Data), frame.Width*frame.Height*4)
	}
}

func waitForColorFrame(
	t *testing.T,
	ctx context.Context,
	capture func() (chrome.CapturedFrame, error),
	match func(color.RGBA) bool,
) chrome.CapturedFrame {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var last chrome.CapturedFrame
	var lastErr error
	for time.Now().Before(deadline) {
		frame, err := capture()
		if err == nil {
			last, lastErr = frame, nil
			if match(sampleCenterColor(frame)) {
				return frame
			}
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			t.Fatalf("context canceled waiting for page color: %v (last err: %v)", ctx.Err(), lastErr)
		case <-time.After(50 * time.Millisecond):
		}
	}
	if lastErr != nil {
		t.Fatalf("capture failed before matching color: %v", lastErr)
	}
	got := sampleCenterColor(last)
	t.Fatalf("center pixel (%d,%d,%d) did not match expected color", got.R, got.G, got.B)
	return last
}

func sampleCenterColor(frame chrome.CapturedFrame) color.RGBA {
	if frame.Width == 0 || frame.Height == 0 || len(frame.Data) < frame.Width*frame.Height*4 {
		return color.RGBA{}
	}
	idx := ((frame.Height/2)*frame.Width + (frame.Width / 2)) * 4
	return color.RGBA{
		R: frame.Data[idx],
		G: frame.Data[idx+1],
		B: frame.Data[idx+2],
		A: frame.Data[idx+3],
	}
}

func TestClientMultiTabNavigationAndHistoryRealChromium(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome multi-tab CDP test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	var reloads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/one":
			_, _ = w.Write([]byte(`<!doctype html><html><head><title>Page One</title></head><body style="margin:0;background:#e02020;"></body></html>`))
		case "/two":
			n := reloads.Add(1)
			_, _ = fmt.Fprintf(w, `<!doctype html><html><head><title>Page Two #%d</title></head><body style="margin:0;background:#10c020;"></body></html>`, n)
		case "/three":
			_, _ = w.Write([]byte(`<!doctype html><html><head><title>Page Three</title></head><body style="margin:0;background:#2040e0;"></body></html>`))
		default:
			_, _ = w.Write([]byte(`<!doctype html><html><head><title>Home</title></head><body></body></html>`))
		}
	}))
	defer srv.Close()

	proc := chrome.NewProcess(chrome.ProcessConfig{
		UserDataDir:   filepath.Join(t.TempDir(), "profile"),
		InitialWidth:  320,
		InitialHeight: 240,
	})
	t.Cleanup(func() { _ = proc.Close() })
	if err := proc.Start(ctx); err != nil {
		t.Fatalf("proc.Start() error = %v", err)
	}

	client := chrome.NewClient(proc.CDPAddr())
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("client.Connect() error = %v", err)
	}

	stateCh, unsub := client.WatchState()
	defer unsub()

	tab1 := client.FocusedPageID()
	if err := client.Navigate(ctx, srv.URL+"/one"); err != nil {
		t.Fatalf("Navigate(/one) error = %v", err)
	}
	waitForWorkspaceState(t, client, stateCh, func(s protocol.WorkspaceState) bool {
		return focusedPageMatches(s, tab1, "Page One", "/one")
	})

	if err := client.Navigate(ctx, srv.URL+"/two"); err != nil {
		t.Fatalf("Navigate(/two) error = %v", err)
	}
	waitForWorkspaceState(t, client, stateCh, func(s protocol.WorkspaceState) bool {
		return focusedPageMatches(s, tab1, "Page Two #1", "/two")
	})

	if err := client.Reload(ctx); err != nil {
		t.Fatalf("Reload() error = %v", err)
	}
	waitForWorkspaceState(t, client, stateCh, func(s protocol.WorkspaceState) bool {
		return focusedPageMatches(s, tab1, "Page Two #2", "/two")
	})

	if err := client.Back(ctx); err != nil {
		t.Fatalf("Back() error = %v", err)
	}
	waitForWorkspaceState(t, client, stateCh, func(s protocol.WorkspaceState) bool {
		return focusedPageMatches(s, tab1, "Page One", "/one")
	})

	if err := client.Forward(ctx); err != nil {
		t.Fatalf("Forward() error = %v", err)
	}
	waitForWorkspaceState(t, client, stateCh, func(s protocol.WorkspaceState) bool {
		return focusedPageMatches(s, tab1, "Page Two", "/two")
	})

	tab2, err := client.NewTab(ctx, srv.URL+"/three")
	if err != nil {
		t.Fatalf("NewTab(/three) error = %v", err)
	}
	waitForWorkspaceState(t, client, stateCh, func(s protocol.WorkspaceState) bool {
		return len(s.Pages) == 2 && focusedPageMatches(s, tab2, "Page Three", "/three")
	})
	waitForColorFrame(t, ctx, func() (chrome.CapturedFrame, error) {
		return client.CaptureScreenshot(ctx)
	}, func(c color.RGBA) bool {
		return c.R < 80 && c.G < 110 && c.B > 170
	})

	if err := client.SelectPage(ctx, tab1); err != nil {
		t.Fatalf("SelectPage(tab1) error = %v", err)
	}
	waitForColorFrame(t, ctx, func() (chrome.CapturedFrame, error) {
		return client.CaptureScreenshot(ctx)
	}, func(c color.RGBA) bool {
		return c.R < 80 && c.G > 150 && c.B < 80
	})

	if err := client.CloseTab(ctx, tab2); err != nil {
		t.Fatalf("CloseTab(tab2) error = %v", err)
	}
	waitForWorkspaceState(t, client, stateCh, func(s protocol.WorkspaceState) bool {
		return len(s.Pages) == 1 && s.FocusedPageID == tab1
	})

	if err := client.CloseTab(ctx, tab1); err != nil {
		t.Fatalf("CloseTab(last tab) error = %v", err)
	}
	waitForWorkspaceState(t, client, stateCh, func(s protocol.WorkspaceState) bool {
		return len(s.Pages) == 1 && s.FocusedPageID != "" && s.FocusedPageID != tab1
	})
}

func waitForWorkspaceState(
	t *testing.T,
	client *chrome.Client,
	ch <-chan protocol.WorkspaceState,
	pred func(protocol.WorkspaceState) bool,
) {
	t.Helper()
	if pred(client.WorkspaceState()) {
		return
	}
	deadline := time.After(5 * time.Second)
	for {
		select {
		case s := <-ch:
			if pred(s) {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for WorkspaceState, last = %+v", client.WorkspaceState())
		}
	}
}

func focusedPageMatches(s protocol.WorkspaceState, pageID, titleSubstr, urlSubstr string) bool {
	if s.FocusedPageID != pageID {
		return false
	}
	for _, p := range s.Pages {
		if p.PageID == pageID {
			return strings.Contains(p.Title, titleSubstr) && strings.Contains(p.URL, urlSubstr)
		}
	}
	return false
}
