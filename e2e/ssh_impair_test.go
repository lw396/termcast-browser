//go:build unix

package e2e

import (
	"bytes"
	"io"
	"path/filepath"
	"testing"
	"time"
)

func TestParseSSHCommandArgs(t *testing.T) {
	args := []string{"-o", "BatchMode=yes", "--", "e2e-host", "/tmp/tb", "connect", "--socket", "/tmp/s.sock"}
	got, err := parseSSHCommandArgs(args)
	if err != nil {
		t.Fatalf("parseSSHCommandArgs() error = %v", err)
	}
	want := "/tmp/tb connect --socket /tmp/s.sock"
	if got != want {
		t.Fatalf("parseSSHCommandArgs() = %q, want %q", got, want)
	}

	if _, err := parseSSHCommandArgs([]string{"-o", "BatchMode=yes"}); err == nil {
		t.Fatal("expected error when -- separator is absent")
	}
}

func TestImpairmentCopyPassthroughDelayThrottleAndLiveRecovery(t *testing.T) {
	dir := t.TempDir()
	ctrlPath := filepath.Join(dir, "impair.json")
	shim := ImpairedSSHShim{ControlPath: ctrlPath}
	ctrl := newImpairControl(ctrlPath)

	t.Run("unimpaired_passthrough", func(t *testing.T) {
		shim.Set(t, SSHImpairment{})
		payload := bytes.Repeat([]byte("termcast-fast-"), 512)
		var out bytes.Buffer
		start := time.Now()
		if err := copyWithImpairment(impairStreamCopySpec{
			dst:        &out,
			src:        bytes.NewReader(payload),
			ctrl:       ctrl,
			throttleBW: true,
		}); err != nil {
			t.Fatalf("copyWithImpairment() error = %v", err)
		}
		if !bytes.Equal(out.Bytes(), payload) {
			t.Fatalf("output mismatch: got %d bytes, want %d", out.Len(), len(payload))
		}
		if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
			t.Fatalf("unimpaired copy took %s, want fast passthrough", elapsed)
		}
	})

	t.Run("one_way_delay_injection", func(t *testing.T) {
		shim.Set(t, SSHImpairment{OneWayDelayMs: 60})
		payload := []byte("hello-delayed-packet")
		var out bytes.Buffer
		start := time.Now()
		if err := copyWithImpairment(impairStreamCopySpec{
			dst:        &out,
			src:        bytes.NewReader(payload),
			ctrl:       ctrl,
			throttleBW: false,
		}); err != nil {
			t.Fatalf("copyWithImpairment(delay) error = %v", err)
		}
		if !bytes.Equal(out.Bytes(), payload) {
			t.Fatalf("delayed payload mismatch: got %q, want %q", out.String(), string(payload))
		}
		if elapsed := time.Since(start); elapsed < 45*time.Millisecond {
			t.Fatalf("delayed copy took %s, want >= 45ms", elapsed)
		}
	})

	t.Run("bandwidth_cap_and_live_recovery", func(t *testing.T) {
		// 400 kbps = 50 KB/s; 20 KB should take >= 250ms under cap (after tiny burst).
		shim.Set(t, SSHImpairment{BandwidthKbps: 400, BurstBytes: 2048})
		pr, pw := io.Pipe()
		var out bytes.Buffer
		done := make(chan error, 1)
		go func() {
			done <- copyWithImpairment(impairStreamCopySpec{
				dst:        &out,
				src:        pr,
				ctrl:       ctrl,
				throttleBW: true,
			})
		}()

		throttledChunk := bytes.Repeat([]byte("A"), 16*1024)
		startThrottle := time.Now()
		if _, err := pw.Write(throttledChunk); err != nil {
			t.Fatalf("write throttled chunk: %v", err)
		}
		if elapsed := time.Since(startThrottle); elapsed < 200*time.Millisecond {
			t.Fatalf("throttled 16KB write finished in %s, want >= 200ms at 400 kbps", elapsed)
		}

		// Lift impairment live mid-stream: subsequent 32KB should flush quickly without dropping bytes.
		shim.Set(t, SSHImpairment{})
		recoveredChunk := bytes.Repeat([]byte("B"), 32*1024)
		startRecover := time.Now()
		if _, err := pw.Write(recoveredChunk); err != nil {
			t.Fatalf("write recovered chunk: %v", err)
		}
		_ = pw.Close()
		if err := <-done; err != nil {
			t.Fatalf("copyWithImpairment() error = %v", err)
		}
		if elapsed := time.Since(startRecover); elapsed > 250*time.Millisecond {
			t.Fatalf("recovered 32KB write took %s, want fast recovery", elapsed)
		}

		want := append(throttledChunk, recoveredChunk...)
		if !bytes.Equal(out.Bytes(), want) {
			t.Fatalf("stream byte integrity broken across live recovery: got %d bytes, want %d", out.Len(), len(want))
		}
	})
}
