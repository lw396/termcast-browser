//go:build unix

package e2e

import (
	"bytes"
	"cmp"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const (
	sshImpairProxyEnv    = "TERMCAST_E2E_SSH_PROXY"
	sshImpairControlEnv  = "TERMCAST_E2E_SSH_IMPAIR_FILE"
	impairSleepSlice     = 15 * time.Millisecond
	impairThrottledChunk = 2048
	impairDefaultChunk   = 8192
)

type SSHImpairment struct {
	BandwidthKbps int `json:"bandwidth_kbps,omitzero"`
	OneWayDelayMs int `json:"one_way_delay_ms,omitzero"`
	BurstBytes    int `json:"burst_bytes,omitzero"`
}

type ImpairedSSHShim struct {
	BinPath     string
	ControlPath string
}

func NewImpairedSSHShim(t *testing.T, dir string) ImpairedSSHShim {
	t.Helper()

	controlPath := filepath.Join(dir, "ssh-impair-control.json")
	shim := ImpairedSSHShim{
		BinPath:     filepath.Join(dir, "ssh-impair-shim.sh"),
		ControlPath: controlPath,
	}
	shim.Set(t, SSHImpairment{})

	testBin, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable() error = %v", err)
	}
	script := fmt.Sprintf("#!/bin/sh\nexec env %s=1 %s=%q %q \"$@\"\n",
		sshImpairProxyEnv, sshImpairControlEnv, controlPath, testBin)
	if err := os.WriteFile(shim.BinPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write impaired ssh shim: %v", err)
	}
	return shim
}

func (s ImpairedSSHShim) Set(t *testing.T, profile SSHImpairment) {
	t.Helper()

	data, err := json.Marshal(profile)
	if err != nil {
		t.Fatalf("marshal ssh impairment: %v", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.ControlPath), "impair-*.tmp")
	if err != nil {
		t.Fatalf("create temp impairment control file: %v", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		t.Fatalf("write impairment control file: %v", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		t.Fatalf("close impairment control file: %v", err)
	}
	if err := os.Rename(tmpPath, s.ControlPath); err != nil {
		_ = os.Remove(tmpPath)
		t.Fatalf("rename impairment control file: %v", err)
	}
}

func parseSSHCommandArgs(args []string) (string, error) {
	sepIdx := -1
	for i, arg := range args {
		if arg == "--" {
			sepIdx = i
			break
		}
	}
	if sepIdx < 0 || sepIdx+2 >= len(args) {
		return "", fmt.Errorf("ssh shim args missing '-- <host> <cmd>': %v", args)
	}
	return strings.Join(args[sepIdx+2:], " "), nil
}

func runImpairedSSHProxy(args []string) int {
	remoteCmd, err := parseSSHCommandArgs(args)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		return 2
	}

	cmd := exec.Command("/bin/sh", "-c", "exec "+remoteCmd)
	childIn, err := cmd.StdinPipe()
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "impaired ssh proxy stdin pipe: %v\n", err)
		return 1
	}
	childOut, err := cmd.StdoutPipe()
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "impaired ssh proxy stdout pipe: %v\n", err)
		return 1
	}
	cmd.Stderr = os.Stderr

	if err := cmd.Start(); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "impaired ssh proxy start: %v\n", err)
		return 1
	}

	ctrl := newImpairControl(os.Getenv(sshImpairControlEnv))
	go func() {
		_ = copyWithImpairment(impairStreamCopySpec{
			dst:        childIn,
			src:        os.Stdin,
			ctrl:       ctrl,
			throttleBW: false,
		})
		_ = childIn.Close()
	}()

	_ = copyWithImpairment(impairStreamCopySpec{
		dst:        os.Stdout,
		src:        childOut,
		ctrl:       ctrl,
		throttleBW: true,
	})
	_ = childIn.Close()

	if err := cmd.Wait(); err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			return exitErr.ExitCode()
		}
		return 1
	}
	return 0
}

type impairControl struct {
	path    string
	mu      sync.Mutex
	lastMod time.Time
	lastIno uint64
	loaded  bool
	profile SSHImpairment
}

func newImpairControl(path string) *impairControl {
	return &impairControl{path: path}
}

func (c *impairControl) current() SSHImpairment {
	if c == nil || c.path == "" {
		return SSHImpairment{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	info, err := os.Stat(c.path)
	if err != nil {
		return c.profile
	}
	ino := statInode(info)
	if c.loaded && info.ModTime().Equal(c.lastMod) && ino == c.lastIno {
		return c.profile
	}

	data, err := os.ReadFile(c.path)
	if err != nil {
		return c.profile
	}
	var next SSHImpairment
	if err := json.Unmarshal(data, &next); err != nil {
		return c.profile
	}
	c.profile = next
	c.lastMod = info.ModTime()
	c.lastIno = ino
	c.loaded = true
	return c.profile
}

func statInode(info os.FileInfo) uint64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return st.Ino
	}
	return 0
}

type impairStreamCopySpec struct {
	dst        io.Writer
	src        io.Reader
	ctrl       *impairControl
	throttleBW bool
}

type delayedChunk struct {
	deliverAt time.Time
	data      []byte
}

type impairPump struct {
	spec   impairStreamCopySpec
	bucket impairTokenBucket
	queued chan<- delayedChunk
	doneCh <-chan struct{}
}

func copyWithImpairment(spec impairStreamCopySpec) error {
	queued := make(chan delayedChunk, 256)
	doneCh := make(chan struct{})
	var writeErr error
	var wg sync.WaitGroup

	wg.Go(func() {
		defer close(doneCh)
		writeErr = drainDelayedChunks(spec.dst, queued, spec.ctrl)
	})

	pump := impairPump{spec: spec, queued: queued, doneCh: doneCh}
	readErr := pump.run()
	close(queued)
	wg.Wait()

	if readErr != nil {
		return readErr
	}
	return writeErr
}

func drainDelayedChunks(dst io.Writer, queued <-chan delayedChunk, ctrl *impairControl) error {
	for chunk := range queued {
		waitUntilDeliverable(chunk.deliverAt, ctrl)
		if _, err := dst.Write(chunk.data); err != nil {
			return err
		}
	}
	return nil
}

func waitUntilDeliverable(deliverAt time.Time, ctrl *impairControl) {
	for {
		rem := time.Until(deliverAt)
		if rem <= 0 {
			return
		}
		if ctrl.current().OneWayDelayMs <= 0 {
			return
		}
		time.Sleep(min(rem, impairSleepSlice))
	}
}

func (p *impairPump) run() error {
	buf := make([]byte, impairDefaultChunk)
	for {
		readLimit := len(buf)
		if p.spec.throttleBW && p.spec.ctrl.current().BandwidthKbps > 0 {
			readLimit = impairThrottledChunk
		}
		n, err := p.spec.src.Read(buf[:readLimit])
		if n > 0 && !p.enqueue(buf[:n]) {
			return nil
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func (p *impairPump) enqueue(data []byte) bool {
	offset := 0
	for offset < len(data) {
		prof := p.spec.ctrl.current()
		step := len(data) - offset
		if p.spec.throttleBW && prof.BandwidthKbps > 0 {
			step = min(step, impairThrottledChunk)
			p.bucket.waitForBytes(step, p.spec.ctrl)
			prof = p.spec.ctrl.current()
		} else {
			p.bucket.reset()
		}

		chunk := delayedChunk{
			deliverAt: time.Now().Add(time.Duration(max(0, prof.OneWayDelayMs)) * time.Millisecond),
			data:      bytes.Clone(data[offset : offset+step]),
		}
		select {
		case p.queued <- chunk:
		case <-p.doneCh:
			return false
		}
		offset += step
	}
	return true
}

type impairTokenBucket struct {
	tokens     float64
	lastRefill time.Time
	lastKbps   int
}

func (b *impairTokenBucket) reset() {
	b.tokens = 0
	b.lastRefill = time.Time{}
	b.lastKbps = 0
}

func (b *impairTokenBucket) waitForBytes(n int, ctrl *impairControl) {
	need := float64(n)
	for {
		prof := ctrl.current()
		if prof.BandwidthKbps <= 0 {
			b.reset()
			return
		}

		bytesPerSec := float64(prof.BandwidthKbps) * 1000.0 / 8.0
		burst := float64(cmp.Or(prof.BurstBytes, max(impairThrottledChunk, int(bytesPerSec*0.1))))
		now := time.Now()
		if b.lastRefill.IsZero() || b.lastKbps != prof.BandwidthKbps {
			b.tokens = burst
			b.lastRefill = now
			b.lastKbps = prof.BandwidthKbps
		} else {
			elapsed := now.Sub(b.lastRefill).Seconds()
			b.tokens = min(burst, b.tokens+elapsed*bytesPerSec)
			b.lastRefill = now
		}

		if b.tokens >= need {
			b.tokens -= need
			return
		}
		waitDur := time.Duration(((need - b.tokens) / bytesPerSec) * float64(time.Second))
		time.Sleep(min(max(waitDur, time.Millisecond), impairSleepSlice))
	}
}
