//go:build linux

package e2e

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/creack/pty"
)

type TrackingSSHShim struct {
	BinPath    string
	ExitMarker string
}

func WriteTrackingSSHShim(t *testing.T, dir string) TrackingSSHShim {
	t.Helper()
	exitMarker := filepath.Join(dir, "ssh-shim-exited")
	binPath := filepath.Join(dir, "ssh-track-shim.sh")
	script := fmt.Sprintf(`#!/bin/sh
while [ "$#" -gt 0 ]; do
  if [ "$1" = "--" ]; then
    shift
    break
  fi
  shift
done
shift
case "$*" in
  *" connect"*)
    rm -f %q
    /bin/sh -c "exec $*"
    status=$?
    echo "$status" > %q
    exit "$status"
    ;;
  *)
    exec /bin/sh -c "exec $*"
    ;;
esac
`, exitMarker, exitMarker)
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write tracking ssh shim: %v", err)
	}
	return TrackingSSHShim{
		BinPath:    binPath,
		ExitMarker: exitMarker,
	}
}

func (s TrackingSSHShim) Exited() bool {
	_, err := os.Stat(s.ExitMarker)
	return err == nil
}

func (s TrackingSSHShim) WaitExited(t *testing.T, timeout time.Duration) {
	t.Helper()
	if !waitUntil(timeout, s.Exited) {
		t.Fatalf("SSH shim has not exited within %s (marker %s absent)", timeout, s.ExitMarker)
	}
}

type AttachSSHOptions struct {
	SSHBin    string
	Size      pty.Winsize
	ExtraArgs []string
}

func (h *Harness) StartAttachWithSSHBin(t *testing.T, opts AttachSSHOptions) (*PTYProcess, error) {
	t.Helper()
	args := []string{
		"attach",
		"--ssh-bin", opts.SSHBin,
		"--remote-bin", h.BinaryPath,
		"--socket", h.SocketPath,
	}
	args = append(args, opts.ExtraArgs...)
	args = append(args, "e2e-host")

	return StartPTY(t.Context(), PTYConfig{
		Command: h.BinaryPath,
		Args:    args,
		Env:     h.Env(),
		Size:    opts.Size,
	})
}

func StartUDPBlackhole(t *testing.T) string {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket(udp blackhole) error = %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	return pc.LocalAddr().String()
}
