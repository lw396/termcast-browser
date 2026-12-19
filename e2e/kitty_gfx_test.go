//go:build unix

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
)

func TestE2EKittyGraphicsSHMAndFallbackModes(t *testing.T) {
	if _, err := os.Stat("/dev/shm"); err != nil {
		t.Skip("/dev/shm unavailable on this platform")
	}

	pageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!doctype html>
<html>
<body style="margin:0;display:flex;width:100vw;height:100vh;overflow:hidden;">
  <div style="width:50vw;height:100vh;background:#e02020;"></div>
  <div style="width:50vw;height:100vh;background:#2040e0;"></div>
</body>
</html>`))
	}))
	defer pageSrv.Close()

	t.Run("shm_t_s", func(t *testing.T) {
		runKittyGraphicsModeE2E(t, kittyModeScenario{
			pageURL:    pageSrv.URL,
			cfg:        VirtualKittyConfig{SupportSHM: true, SupportFile: true},
			wantMedium: "s",
		})
	})

	t.Run("file_t_f_fallback", func(t *testing.T) {
		runKittyGraphicsModeE2E(t, kittyModeScenario{
			pageURL:    pageSrv.URL,
			cfg:        VirtualKittyConfig{SupportSHM: false, SupportFile: true},
			wantMedium: "f",
		})
	})

	t.Run("inline_t_d_o_z_fallback", func(t *testing.T) {
		runKittyGraphicsModeE2E(t, kittyModeScenario{
			pageURL:    pageSrv.URL,
			cfg:        VirtualKittyConfig{SupportSHM: false, SupportFile: false},
			wantMedium: "d",
		})
	})
}

type kittyModeScenario struct {
	pageURL    string
	cfg        VirtualKittyConfig
	wantMedium string
}

func runKittyGraphicsModeE2E(t *testing.T, sc kittyModeScenario) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	h := NewHarness(t, testBinaryPath)
	serveCmd, err := h.StartServe("--initial-url", sc.pageURL, "--codec", "vp8")
	if err != nil {
		t.Fatalf("StartServe() error = %v", err)
	}
	t.Cleanup(func() {
		h.StopDaemon()
		_ = serveCmd.Wait()
	})
	if err := h.WaitForSocket(ctx, 15*time.Second); err != nil {
		t.Fatalf("WaitForSocket() error = %v", err)
	}

	viewer, err := h.StartAttach(ctx, pty.Winsize{Rows: 30, Cols: 100, X: 1000, Y: 600}, "--codec", "vp8")
	if err != nil {
		t.Fatalf("StartAttach() error = %v", err)
	}
	defer viewer.Close()
	viewerPID := viewer.PID()

	vt := NewVirtualKittyTerminal(viewer, sc.cfg)
	matched := waitForMatchedKittyModeFrame(t, vt, sc.wantMedium)

	if err := viewer.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("Signal(SIGTERM) error = %v", err)
	}
	waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
	defer waitCancel()
	if err := viewer.Wait(waitCtx); err != nil {
		t.Fatalf("viewer exit error = %v", err)
	}

	assertCleanResourcesAfterExit(t, viewerPID, matched)
	if h.DaemonPID() <= 0 {
		t.Fatal("expected host daemon to remain alive after viewer disconnects")
	}
}

func waitForMatchedKittyModeFrame(t *testing.T, vt *VirtualKittyTerminal, wantMedium string) CapturedKittyFrame {
	t.Helper()
	var matched CapturedKittyFrame
	waitForCondition(t, 15*time.Second, func() error {
		if err := vt.Step(); err != nil {
			return err
		}
		if !vt.HasSyncOutput {
			return fmt.Errorf("missing synchronized output wrapper; queries=%v frames=%d", vt.QueriesSeen, len(vt.Frames))
		}
		for i := len(vt.Frames) - 1; i >= 0; i-- {
			f := vt.Frames[i]
			if f.Medium != wantMedium {
				continue
			}
			if f.MatchesSplitRedBlue() {
				matched = f
				return nil
			}
		}
		return fmt.Errorf("waiting for t=%s red/blue frame; queries=%v captured=%d", wantMedium, vt.QueriesSeen, len(vt.Frames))
	})
	return matched
}

func assertCleanResourcesAfterExit(t *testing.T, viewerPID int, matched CapturedKittyFrame) {
	t.Helper()
	leaked, err := HasLeakedSHMForPID(viewerPID)
	if err != nil {
		t.Fatalf("HasLeakedSHMForPID() error = %v", err)
	}
	if len(leaked) > 0 {
		t.Fatalf("leaked POSIX SHM objects in /dev/shm after viewer exit: %v", leaked)
	}

	if matched.ResourcePath != "" {
		if _, err := os.Stat(matched.ResourcePath); !os.IsNotExist(err) {
			t.Fatalf("resource %s still exists after viewer exit, err = %v", matched.ResourcePath, err)
		}
		if matched.Medium == "f" {
			tempDir := filepath.Dir(matched.ResourcePath)
			if _, err := os.Stat(tempDir); !os.IsNotExist(err) {
				t.Fatalf("temp dir %s still exists after viewer exit, err = %v", tempDir, err)
			}
		}
	}
}
