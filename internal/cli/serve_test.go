package cli

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func TestServeValidatesHWAccelFlagAndEnv(t *testing.T) {
	t.Run("flag rejects invalid mode", func(t *testing.T) {
		var stderr bytes.Buffer
		err := runWithIO(t.Context(), []string{"termcast-browser", "serve", "--hwaccel", "bogus"}, appIO{stderr: &stderr})
		if err == nil || !strings.Contains(err.Error(), "hwaccel") {
			t.Fatalf("serve --hwaccel bogus error = %v, want hwaccel error", err)
		}
	})

	t.Run("env overrides hwaccel mode", func(t *testing.T) {
		t.Setenv("TERMCAST_HWACCEL", "bogus")
		var stderr bytes.Buffer
		err := runWithIO(t.Context(), []string{"termcast-browser", "serve"}, appIO{stderr: &stderr})
		if err == nil || !strings.Contains(err.Error(), "hwaccel") {
			t.Fatalf("serve with TERMCAST_HWACCEL=bogus error = %v, want hwaccel error", err)
		}
	})
}

func TestServeValidatesCodecAndQUICAddrEnv(t *testing.T) {
	t.Run("rejects invalid codec before browser ensure", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		var stderr bytes.Buffer
		err := runWithIO(t.Context(), []string{"termcast-browser", "serve", "--codec", "invalid", "--no-auto-install"}, appIO{stderr: &stderr})
		if err == nil || !strings.Contains(err.Error(), "unsupported codec") {
			t.Fatalf("serve --codec invalid error = %v, want unsupported codec", err)
		}
	})

	t.Run("TERMCAST_QUIC_ADDR is honored by serve", func(t *testing.T) {
		t.Setenv("TERMCAST_QUIC_ADDR", "not-a-valid-udp-addr")
		var stderr bytes.Buffer
		err := runWithIO(t.Context(), []string{
			"termcast-browser", "serve",
			"--socket", filepath.Join(t.TempDir(), "s.sock"),
			"--cdp-url", "ws://127.0.0.1:1/devtools/browser/fake",
		}, appIO{stderr: &stderr})
		if err == nil || !strings.Contains(err.Error(), "listen quic udp") {
			t.Fatalf("serve with invalid TERMCAST_QUIC_ADDR error = %v, want listen quic udp error", err)
		}
	})
}
