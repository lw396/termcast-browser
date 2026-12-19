//go:build linux

package e2e

import (
	"fmt"
	"image"
	"image/color"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
)

type TopBarTestSite struct {
	BaseURL      string
	redClicks    atomic.Int32
	greenReloads atomic.Int32
	mu           sync.Mutex
	lastQuery    string
}

func NewTopBarTestSite(t *testing.T) *TopBarTestSite {
	t.Helper()
	site := &TopBarTestSite{}
	srv := httptest.NewServer(http.HandlerFunc(site.serveHTTP))
	t.Cleanup(srv.Close)
	site.BaseURL = srv.URL
	return site
}

func (s *TopBarTestSite) RedClicks() int {
	return int(s.redClicks.Load())
}

func (s *TopBarTestSite) GreenReloads() int {
	return int(s.greenReloads.Load())
}

func (s *TopBarTestSite) LastQuery() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastQuery
}

func (s *TopBarTestSite) serveHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/red-click":
		s.redClicks.Add(1)
		w.WriteHeader(http.StatusNoContent)
	case "/green":
		n := s.greenReloads.Add(1)
		s.mu.Lock()
		s.lastQuery = r.URL.Query().Get("q")
		s.mu.Unlock()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, `<!doctype html><html><head><title>Green #%d</title></head><body style="margin:0;background:#20c840;"></body></html>`, n)
	case "/blue":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>Blue Tab</title></head><body style="margin:0;background:#2040e0;"></body></html>`))
	default:
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html>
<html>
<head><title>Red Home</title></head>
<body style="margin:0;background:#e02020;">
<button id="cover" style="position:fixed;left:0;top:0;width:400px;height:160px;opacity:0;" onclick="fetch('/red-click')">Hit</button>
</body>
</html>`))
	}
}

type colorMatcher struct {
	label string
	match func(color.RGBA) bool
}

func isRedPixel(c color.RGBA) bool {
	return c.R > 170 && c.G < 80 && c.B < 80
}

func isGreenPixel(c color.RGBA) bool {
	return c.R < 80 && c.G > 150 && c.B < 100
}

func isBluePixel(c color.RGBA) bool {
	return c.R < 80 && c.G < 110 && c.B > 170
}

func writeSGRClick(t *testing.T, viewer *PTYProcess, cell image.Point) {
	t.Helper()
	seq := fmt.Sprintf("\x1b[<0;%d;%dM\x1b[<0;%d;%dm", cell.X, cell.Y, cell.X, cell.Y)
	if _, err := viewer.Write([]byte(seq)); err != nil {
		t.Fatalf("Write(click %d,%d) error = %v", cell.X, cell.Y, err)
	}
}
