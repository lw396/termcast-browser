//go:build unix

package e2e

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
)

func TestE2ERemoteSyncAutoInstallsMissingBinaryAndConnects(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()

	v020Bin := buildVersionedBinary(t, "v0.2.0")
	fix := newRemoteReleaseFixture(t, remoteReleaseOptions{
		tag:        "v0.2.0",
		binaryPath: v020Bin,
		chunkDelay: 35 * time.Millisecond,
	})
	env := newRemoteSyncEnv(t, fix.server.URL)

	proc, err := StartPTY(ctx, PTYConfig{
		Command: v020Bin,
		Args: []string{
			"attach",
			"--ssh-bin", env.sshShim,
			"--socket", env.socketPath,
			"sync-host",
		},
		Env:  env.env,
		Size: pty.Winsize{Cols: 80, Rows: 24, X: 640, Y: 384},
	})
	if err != nil {
		t.Fatalf("StartPTY(attach) error = %v", err)
	}
	defer proc.Close()

	_ = NewVirtualKittyTerminal(proc, VirtualKittyConfig{SupportSHM: true, SupportFile: true})

	if !waitUntil(30*time.Second, func() bool {
		return strings.Contains(proc.Output(), "\x1b[?1049h")
	}) {
		t.Fatalf("attach never entered Alt Screen after remote sync; output=%q", proc.Output())
	}

	rawOut := proc.Output()
	preCanvas := rawOut[:strings.Index(rawOut, "\x1b[?1049h")]
	for _, want := range []string{"Downloading", "Verifying SHA256", "Installed termcast-browser v0.2.0"} {
		if !strings.Contains(preCanvas, want) {
			t.Fatalf("pre-canvas output missing %q:\n%q", want, preCanvas)
		}
	}

	if gotVer := env.readRemoteBinaryVersion(t); gotVer != "v0.2.0" {
		t.Fatalf("installed remote binary version = %q, want v0.2.0", gotVer)
	}
	assertNoHiddenTempFiles(t, filepath.Dir(env.remoteLocalBin()))
	if _, err := os.Stat(env.sudoMarker); err == nil {
		t.Fatal("remote sync unexpectedly invoked sudo")
	}

	if _, err := proc.Write([]byte{0x11}); err != nil {
		t.Fatalf("send Ctrl+Q error = %v", err)
	}
	waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
	defer waitCancel()
	if err := proc.Wait(waitCtx); err != nil {
		t.Fatalf("attach did not exit cleanly on Ctrl+Q: %v", err)
	}

	h := &Harness{SocketPath: env.socketPath}
	if h.DaemonPID() <= 0 {
		t.Fatal("autostarted Host Daemon should remain alive after Viewer disconnects")
	}
}

func TestE2ERemoteSyncRejectsSHA256Mismatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	v020Bin := buildVersionedBinary(t, "v0.2.0")
	fix := newRemoteReleaseFixture(t, remoteReleaseOptions{
		tag:        "v0.2.0",
		binaryPath: v020Bin,
		badSHA:     true,
	})
	env := newRemoteSyncEnv(t, fix.server.URL)

	cmd := exec.CommandContext(ctx, v020Bin,
		"attach",
		"--ssh-bin", env.sshShim,
		"--socket", env.socketPath,
		"sync-host",
	)
	cmd.Env = env.env
	res, err := runCommand(cmd)
	if err == nil {
		t.Fatalf("attach with bad SHA256 unexpectedly succeeded:\nstdout=%s\nstderr=%s", res.Stdout, res.Stderr)
	}
	if strings.Contains(res.Stdout, "\x1b[?1049h") {
		t.Fatal("attach entered Alt Screen despite SHA256 mismatch")
	}
	if !strings.Contains(res.Stderr, "SHA256 checksum mismatch") {
		t.Fatalf("stderr = %q, want SHA256 checksum mismatch", res.Stderr)
	}

	entries, readErr := os.ReadDir(filepath.Dir(env.remoteLocalBin()))
	if readErr == nil && len(entries) != 0 {
		t.Fatalf("expected clean remote ~/.local/bin after SHA256 mismatch, found %d entries", len(entries))
	}
}

func TestE2ERemoteSyncVersionMismatchPreservesLiveHostDaemonPID(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	v010Bin := buildVersionedBinary(t, "v0.1.0")
	v020Bin := buildVersionedBinary(t, "v0.2.0")
	fix := newRemoteReleaseFixture(t, remoteReleaseOptions{
		tag:        "v0.2.0",
		binaryPath: v020Bin,
	})
	env := newRemoteSyncEnv(t, fix.server.URL)
	env.installRemoteBinaryCopy(t, v010Bin)

	daemonPID := env.startRemoteDaemon(t, env.remoteLocalBin())
	h := &Harness{SocketPath: env.socketPath}

	t.Run("interactive confirmation upgrades disk binary without killing Host Daemon", func(t *testing.T) {
		proc, err := StartPTY(ctx, PTYConfig{
			Command: v020Bin,
			Args: []string{
				"attach",
				"--ssh-bin", env.sshShim,
				"--socket", env.socketPath,
				"sync-host",
			},
			Env:  env.env,
			Size: pty.Winsize{Cols: 80, Rows: 24, X: 640, Y: 384},
		})
		if err != nil {
			t.Fatalf("StartPTY(attach mismatch) error = %v", err)
		}
		defer proc.Close()

		_ = NewVirtualKittyTerminal(proc, VirtualKittyConfig{SupportSHM: true, SupportFile: true})

		if !waitUntil(10*time.Second, func() bool {
			return strings.Contains(proc.Output(), "[y/N]:")
		}) {
			t.Fatalf("attach never prompted for upgrade confirmation; output=%q", proc.Output())
		}

		if _, err := proc.Write([]byte("y\n")); err != nil {
			t.Fatalf("write confirmation error = %v", err)
		}

		if !waitUntil(25*time.Second, func() bool {
			return strings.Contains(proc.Output(), "\x1b[?1049h")
		}) {
			t.Fatalf("attach never entered Alt Screen after confirming upgrade; output=%q", proc.Output())
		}

		rawOut := proc.Output()
		preCanvas := rawOut[:strings.Index(rawOut, "\x1b[?1049h")]
		for _, want := range []string{"version mismatch", "Host Daemon", "restart"} {
			if !strings.Contains(preCanvas, want) {
				t.Fatalf("pre-canvas output missing %q:\n%q", want, preCanvas)
			}
		}

		if gotVer := env.readRemoteBinaryVersion(t); gotVer != "v0.2.0" {
			t.Fatalf("remote binary version after confirm = %q, want v0.2.0", gotVer)
		}
		if gotPID := h.DaemonPID(); gotPID != daemonPID {
			t.Fatalf("live Host Daemon PID changed: got %d, want %d", gotPID, daemonPID)
		}

		if _, err := proc.Write([]byte{0x11}); err != nil {
			t.Fatalf("send Ctrl+Q error = %v", err)
		}
		waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
		defer waitCancel()
		if err := proc.Wait(waitCtx); err != nil {
			t.Fatalf("attach did not exit cleanly on Ctrl+Q: %v", err)
		}
		if gotPID := h.DaemonPID(); gotPID != daemonPID {
			t.Fatalf("live Host Daemon PID changed after disconnect: got %d, want %d", gotPID, daemonPID)
		}
	})

	t.Run("auto-upgrade replaces disk binary without prompting and keeps same Host Daemon PID", func(t *testing.T) {
		env.installRemoteBinaryCopy(t, v010Bin)
		if gotPID := h.DaemonPID(); gotPID != daemonPID {
			t.Fatalf("daemon PID before auto-upgrade = %d, want %d", gotPID, daemonPID)
		}

		proc, err := StartPTY(ctx, PTYConfig{
			Command: v020Bin,
			Args: []string{
				"attach",
				"--auto-upgrade",
				"--ssh-bin", env.sshShim,
				"--socket", env.socketPath,
				"sync-host",
			},
			Env:  env.env,
			Size: pty.Winsize{Cols: 80, Rows: 24, X: 640, Y: 384},
		})
		if err != nil {
			t.Fatalf("StartPTY(attach --auto-upgrade) error = %v", err)
		}
		defer proc.Close()

		_ = NewVirtualKittyTerminal(proc, VirtualKittyConfig{SupportSHM: true, SupportFile: true})

		if !waitUntil(25*time.Second, func() bool {
			return strings.Contains(proc.Output(), "\x1b[?1049h")
		}) {
			t.Fatalf("attach --auto-upgrade never entered Alt Screen; output=%q", proc.Output())
		}

		if gotVer := env.readRemoteBinaryVersion(t); gotVer != "v0.2.0" {
			t.Fatalf("remote binary version after --auto-upgrade = %q, want v0.2.0", gotVer)
		}
		if gotPID := h.DaemonPID(); gotPID != daemonPID {
			t.Fatalf("live Host Daemon PID changed during --auto-upgrade: got %d, want %d", gotPID, daemonPID)
		}

		if _, err := proc.Write([]byte{0x11}); err != nil {
			t.Fatalf("send Ctrl+Q error = %v", err)
		}
		waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
		defer waitCancel()
		if err := proc.Wait(waitCtx); err != nil {
			t.Fatalf("attach --auto-upgrade did not exit cleanly on Ctrl+Q: %v", err)
		}
	})
}

func TestE2ERemoteSyncDevBuildAndNoAutoInstall(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	v010Bin := buildVersionedBinary(t, "v0.1.0")
	v020Bin := buildVersionedBinary(t, "v0.2.0")
	fix := newRemoteReleaseFixture(t, remoteReleaseOptions{
		tag:        "v0.2.0",
		binaryPath: v020Bin,
	})

	t.Run("no-auto-install refuses remote download with zero HTTP requests", func(t *testing.T) {
		env := newRemoteSyncEnv(t, fix.server.URL)
		hitsBefore := fix.hits.Load()

		cmd := exec.CommandContext(ctx, v020Bin,
			"attach",
			"--no-auto-install",
			"--ssh-bin", env.sshShim,
			"--socket", env.socketPath,
			"sync-host",
		)
		cmd.Env = env.env
		res, err := runCommand(cmd)
		if err == nil {
			t.Fatalf("attach --no-auto-install unexpectedly succeeded: stdout=%s", res.Stdout)
		}
		if !strings.Contains(res.Stderr, "--no-auto-install") {
			t.Fatalf("stderr = %q, want --no-auto-install", res.Stderr)
		}
		if fix.hits.Load() != hitsBefore {
			t.Fatalf("expected 0 HTTP hits with --no-auto-install, got %d", fix.hits.Load()-hitsBefore)
		}
	})

	t.Run("dev build protects existing remote binary without --remote-version", func(t *testing.T) {
		env := newRemoteSyncEnv(t, fix.server.URL)
		env.installRemoteBinaryCopy(t, v010Bin)
		_ = env.startRemoteDaemon(t, env.remoteLocalBin())
		hitsBefore := fix.hits.Load()

		proc, err := StartPTY(ctx, PTYConfig{
			Command: testBinaryPath,
			Args: []string{
				"attach",
				"--auto-upgrade",
				"--ssh-bin", env.sshShim,
				"--socket", env.socketPath,
				"sync-host",
			},
			Env:  env.env,
			Size: pty.Winsize{Cols: 80, Rows: 24, X: 640, Y: 384},
		})
		if err != nil {
			t.Fatalf("StartPTY(dev attach) error = %v", err)
		}
		defer proc.Close()

		_ = NewVirtualKittyTerminal(proc, VirtualKittyConfig{SupportSHM: true, SupportFile: true})

		if !waitUntil(25*time.Second, func() bool {
			return strings.Contains(proc.Output(), "\x1b[?1049h")
		}) {
			t.Fatalf("dev attach never entered Alt Screen; output=%q", proc.Output())
		}

		if gotVer := env.readRemoteBinaryVersion(t); gotVer != "v0.1.0" {
			t.Fatalf("dev build unexpectedly overwrote remote binary to %q, want v0.1.0", gotVer)
		}
		if fix.hits.Load() != hitsBefore {
			t.Fatalf("dev build made unexpected HTTP requests: %d", fix.hits.Load()-hitsBefore)
		}
		preCanvas := proc.Output()[:strings.Index(proc.Output(), "\x1b[?1049h")]
		if !strings.Contains(preCanvas, "--remote-version") {
			t.Fatalf("dev build pre-canvas missing --remote-version hint:\n%q", preCanvas)
		}

		_, _ = proc.Write([]byte{0x11})
		waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
		defer waitCancel()
		_ = proc.Wait(waitCtx)
	})

	t.Run("dev build with explicit --remote-version installs specified tag", func(t *testing.T) {
		env := newRemoteSyncEnv(t, fix.server.URL)

		proc, err := StartPTY(ctx, PTYConfig{
			Command: testBinaryPath,
			Args: []string{
				"attach",
				"--remote-version", "v0.2.0",
				"--ssh-bin", env.sshShim,
				"--socket", env.socketPath,
				"sync-host",
			},
			Env:  env.env,
			Size: pty.Winsize{Cols: 80, Rows: 24, X: 640, Y: 384},
		})
		if err != nil {
			t.Fatalf("StartPTY(dev --remote-version) error = %v", err)
		}
		defer proc.Close()

		_ = NewVirtualKittyTerminal(proc, VirtualKittyConfig{SupportSHM: true, SupportFile: true})

		if !waitUntil(30*time.Second, func() bool {
			return strings.Contains(proc.Output(), "\x1b[?1049h")
		}) {
			t.Fatalf("dev attach --remote-version never entered Alt Screen; output=%q", proc.Output())
		}

		if gotVer := env.readRemoteBinaryVersion(t); gotVer != "v0.2.0" {
			t.Fatalf("installed remote version = %q, want v0.2.0", gotVer)
		}

		_, _ = proc.Write([]byte{0x11})
		waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
		defer waitCancel()
		if err := proc.Wait(waitCtx); err != nil {
			t.Fatalf("dev attach --remote-version exit error = %v", err)
		}
	})
}
