package ssh

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

type releaseServerFixture struct {
	server *httptest.Server
	hits   atomic.Int32
}

func newReleaseServerFixture(t *testing.T, tag string, payload []byte, badSHA bool) *releaseServerFixture {
	t.Helper()

	asset, err := ReleaseAssetName(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Fatalf("ReleaseAssetName() error = %v", err)
	}
	sum := sha256.Sum256(payload)
	hexSum := hex.EncodeToString(sum[:])
	if badSHA {
		hexSum = strings.Repeat("f", 64)
	}

	fix := &releaseServerFixture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fix.hits.Add(1)
		switch r.URL.Path {
		case "/" + tag + "/checksums.txt":
			_, _ = fmt.Fprintf(w, "%s  %s\n", hexSum, asset)
		case "/" + tag + "/" + asset:
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	fix.server = srv
	t.Cleanup(srv.Close)
	return fix
}

func isolatedRemotePath(t *testing.T, extraDirs ...string) string {
	t.Helper()

	cleanBin := t.TempDir()
	tools := []string{
		"uname", "mkdir", "mktemp", "chmod", "mv", "rm", "awk",
		"curl", "wget", "sha256sum", "shasum", "openssl",
	}
	for _, tool := range tools {
		target, err := exec.LookPath(tool)
		if err != nil {
			continue
		}
		absTarget, err := filepath.Abs(target)
		if err != nil {
			t.Fatalf("Abs(%s) error = %v", target, err)
		}
		if err := os.Symlink(absTarget, filepath.Join(cleanBin, tool)); err != nil {
			t.Fatalf("Symlink(%s) error = %v", tool, err)
		}
	}

	dirs := make([]string, 0, len(extraDirs)+1)
	for _, dir := range extraDirs {
		if dir != "" {
			dirs = append(dirs, dir)
		}
	}
	dirs = append(dirs, cleanBin)
	return strings.Join(dirs, string(os.PathListSeparator))
}

func writeIsolatedSSHShim(t *testing.T, remoteHome string, extraPathDirs ...string) string {
	t.Helper()

	remotePath := isolatedRemotePath(t, extraPathDirs...)
	shimPath := filepath.Join(t.TempDir(), "ssh-sync-shim.sh")
	script := fmt.Sprintf(`#!/bin/sh
while [ "$#" -gt 0 ]; do
  if [ "$1" = "--" ]; then
    shift
    break
  fi
  shift
done
shift
export HOME=%q
export PATH=%q
exec /bin/sh -c "exec $*"
`, remoteHome, remotePath)
	if err := os.WriteFile(shimPath, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile(ssh-sync-shim) error = %v", err)
	}
	return shimPath
}

func writeFakeRemoteBinary(t *testing.T, path, ver string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll(%s) error = %v", path, err)
	}
	content := fmt.Sprintf("#!/bin/sh\nif [ \"${1:-}\" = \"--version\" ]; then\n  echo 'termcast-browser version %s'\n  exit 0\nfi\necho ok\n", ver)
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatalf("WriteFile(%s) error = %v", path, err)
	}
}

func TestProbeRemoteChecksPathThenLocalBin(t *testing.T) {
	remoteHome := t.TempDir()
	pathBinDir := filepath.Join(t.TempDir(), "path-bin")
	if err := os.MkdirAll(pathBinDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(pathBinDir) error = %v", err)
	}
	localBin := filepath.Join(remoteHome, ".local", "bin", "termcast-browser")
	writeFakeRemoteBinary(t, localBin, "v0.1.0")

	shim := writeIsolatedSSHShim(t, remoteHome, pathBinDir)

	probe, err := ProbeRemote(t.Context(), SyncConfig{
		Host:   "devbox",
		SSHBin: shim,
	})
	if err != nil {
		t.Fatalf("ProbeRemote(local bin fallback) error = %v", err)
	}
	if !probe.Exists || probe.InPath || probe.BinaryPath != localBin || probe.Version != "v0.1.0" {
		t.Fatalf("ProbeRemote(local bin fallback) = %+v, want exists=true inPath=false path=%s ver=v0.1.0", probe, localBin)
	}

	pathBin := filepath.Join(pathBinDir, "termcast-browser")
	writeFakeRemoteBinary(t, pathBin, "v0.2.0")

	probe2, err := ProbeRemote(t.Context(), SyncConfig{
		Host:   "devbox",
		SSHBin: shim,
	})
	if err != nil {
		t.Fatalf("ProbeRemote(PATH priority) error = %v", err)
	}
	if !probe2.Exists || !probe2.InPath || probe2.BinaryPath != pathBin || probe2.Version != "v0.2.0" {
		t.Fatalf("ProbeRemote(PATH priority) = %+v, want exists=true inPath=true path=%s ver=v0.2.0", probe2, pathBin)
	}
}

func TestSyncRemoteBinaryAutoInstallsMissingWithChecksumAndProgress(t *testing.T) {
	remoteHome := t.TempDir()
	shim := writeIsolatedSSHShim(t, remoteHome)
	payload := []byte("#!/bin/sh\necho 'termcast-browser version v0.2.0'\n")
	fix := newReleaseServerFixture(t, "v0.2.0", payload, false)

	var progress bytes.Buffer
	res, err := SyncRemoteBinary(t.Context(), SyncConfig{
		Host:           "devbox",
		SSHBin:         shim,
		LocalVersion:   "v0.2.0",
		ReleaseBaseURL: fix.server.URL,
		Progress:       &progress,
	})
	if err != nil {
		t.Fatalf("SyncRemoteBinary() error = %v\nprogress:\n%s", err, progress.String())
	}

	wantPath := filepath.Join(remoteHome, ".local", "bin", "termcast-browser")
	if res.Action != SyncActionInstalled || res.RemoteBin != wantPath || res.RemoteVersion != "v0.2.0" {
		t.Fatalf("SyncResult = %+v, want action=installed path=%s ver=v0.2.0", res, wantPath)
	}

	info, err := os.Stat(wantPath)
	if err != nil {
		t.Fatalf("Stat(%s) error = %v", wantPath, err)
	}
	if info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("installed mode = %o, want executable 0755", info.Mode().Perm())
	}
	gotBytes, err := os.ReadFile(wantPath)
	if err != nil || !bytes.Equal(gotBytes, payload) {
		t.Fatalf("installed payload mismatch: got %q, err=%v", gotBytes, err)
	}

	for _, want := range []string{"Downloading", "Verifying SHA256", "Installed termcast-browser v0.2.0"} {
		if !strings.Contains(progress.String(), want) {
			t.Fatalf("progress missing %q:\n%s", want, progress.String())
		}
	}

	entries, err := os.ReadDir(filepath.Dir(wantPath))
	if err != nil {
		t.Fatalf("ReadDir() error = %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "termcast-browser" {
		t.Fatalf("unexpected files in ~/.local/bin after install: %v", entries)
	}
}

func TestSyncRemoteBinaryRejectsSHA256MismatchAndCleansUp(t *testing.T) {
	remoteHome := t.TempDir()
	shim := writeIsolatedSSHShim(t, remoteHome)
	payload := []byte("#!/bin/sh\necho bad\n")
	fix := newReleaseServerFixture(t, "v0.2.0", payload, true)

	var progress bytes.Buffer
	_, err := SyncRemoteBinary(t.Context(), SyncConfig{
		Host:           "devbox",
		SSHBin:         shim,
		LocalVersion:   "v0.2.0",
		ReleaseBaseURL: fix.server.URL,
		Progress:       &progress,
	})
	if !errors.Is(err, ErrRemoteChecksumMismatch) {
		t.Fatalf("SyncRemoteBinary(bad sha) error = %v, want ErrRemoteChecksumMismatch", err)
	}

	localBinDir := filepath.Join(remoteHome, ".local", "bin")
	entries, readErr := os.ReadDir(localBinDir)
	if readErr == nil && len(entries) != 0 {
		t.Fatalf("expected clean ~/.local/bin after checksum failure, found %d entries", len(entries))
	}
}

func TestSyncRemoteBinaryMissingRespectsNoAutoInstall(t *testing.T) {
	remoteHome := t.TempDir()
	shim := writeIsolatedSSHShim(t, remoteHome)
	fix := newReleaseServerFixture(t, "v0.2.0", []byte("unused"), false)

	_, err := SyncRemoteBinary(t.Context(), SyncConfig{
		Host:           "devbox",
		SSHBin:         shim,
		LocalVersion:   "v0.2.0",
		ReleaseBaseURL: fix.server.URL,
		NoAutoInstall:  true,
	})
	if !errors.Is(err, ErrRemoteAutoInstallOff) {
		t.Fatalf("SyncRemoteBinary(--no-auto-install) error = %v, want ErrRemoteAutoInstallOff", err)
	}
	if fix.hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests with --no-auto-install, got %d", fix.hits.Load())
	}
}

func TestSyncRemoteBinaryVersionMismatchPromptAndAutoUpgrade(t *testing.T) {
	newPayload := []byte("#!/bin/sh\necho 'termcast-browser version v0.2.0'\n")

	t.Run("declining prompt keeps old binary and makes zero HTTP calls", func(t *testing.T) {
		remoteHome := t.TempDir()
		localBin := filepath.Join(remoteHome, ".local", "bin", "termcast-browser")
		writeFakeRemoteBinary(t, localBin, "v0.1.0")
		shim := writeIsolatedSSHShim(t, remoteHome)
		fix := newReleaseServerFixture(t, "v0.2.0", newPayload, false)

		var progress bytes.Buffer
		res, err := SyncRemoteBinary(t.Context(), SyncConfig{
			Host:           "devbox",
			SSHBin:         shim,
			LocalVersion:   "v0.2.0",
			ReleaseBaseURL: fix.server.URL,
			PromptIn:       strings.NewReader("n\n"),
			Progress:       &progress,
		})
		if err != nil {
			t.Fatalf("SyncRemoteBinary(decline) error = %v", err)
		}
		if res.Action != SyncActionSkipped || res.RemoteBin != localBin {
			t.Fatalf("SyncResult = %+v, want skipped %s", res, localBin)
		}
		if fix.hits.Load() != 0 {
			t.Fatalf("expected 0 HTTP hits on decline, got %d", fix.hits.Load())
		}
		raw, _ := os.ReadFile(localBin)
		if !strings.Contains(string(raw), "v0.1.0") {
			t.Fatalf("existing binary was unexpectedly modified: %q", raw)
		}
	})

	t.Run("confirming prompt atomically replaces binary and prints daemon reminder", func(t *testing.T) {
		remoteHome := t.TempDir()
		localBin := filepath.Join(remoteHome, ".local", "bin", "termcast-browser")
		writeFakeRemoteBinary(t, localBin, "v0.1.0")
		shim := writeIsolatedSSHShim(t, remoteHome)
		fix := newReleaseServerFixture(t, "v0.2.0", newPayload, false)

		var progress bytes.Buffer
		res, err := SyncRemoteBinary(t.Context(), SyncConfig{
			Host:           "devbox",
			SSHBin:         shim,
			LocalVersion:   "v0.2.0",
			ReleaseBaseURL: fix.server.URL,
			PromptIn:       strings.NewReader("y\n"),
			Progress:       &progress,
		})
		if err != nil {
			t.Fatalf("SyncRemoteBinary(confirm) error = %v", err)
		}
		if res.Action != SyncActionUpgraded || res.RemoteVersion != "v0.2.0" {
			t.Fatalf("SyncResult = %+v, want upgraded v0.2.0", res)
		}
		raw, _ := os.ReadFile(localBin)
		if !bytes.Equal(raw, newPayload) {
			t.Fatalf("binary not replaced: got %q", raw)
		}
		if !strings.Contains(progress.String(), "Host Daemon") || !strings.Contains(progress.String(), "restart") {
			t.Fatalf("progress missing Host Daemon restart reminder:\n%s", progress.String())
		}
	})

	t.Run("auto-upgrade replaces without reading prompt", func(t *testing.T) {
		remoteHome := t.TempDir()
		localBin := filepath.Join(remoteHome, ".local", "bin", "termcast-browser")
		writeFakeRemoteBinary(t, localBin, "v0.1.0")
		shim := writeIsolatedSSHShim(t, remoteHome)
		fix := newReleaseServerFixture(t, "v0.2.0", newPayload, false)

		var progress bytes.Buffer
		res, err := SyncRemoteBinary(t.Context(), SyncConfig{
			Host:           "devbox",
			SSHBin:         shim,
			LocalVersion:   "v0.2.0",
			ReleaseBaseURL: fix.server.URL,
			AutoUpgrade:    true,
			Progress:       &progress,
		})
		if err != nil {
			t.Fatalf("SyncRemoteBinary(auto-upgrade) error = %v", err)
		}
		if res.Action != SyncActionUpgraded {
			t.Fatalf("SyncResult.Action = %q, want upgraded", res.Action)
		}
		raw, _ := os.ReadFile(localBin)
		if !bytes.Equal(raw, newPayload) {
			t.Fatalf("binary not replaced: got %q", raw)
		}
	})
}

func TestSyncRemoteBinaryDevBuildBehavior(t *testing.T) {
	t.Run("dev build does not overwrite existing remote binary without --remote-version", func(t *testing.T) {
		remoteHome := t.TempDir()
		localBin := filepath.Join(remoteHome, ".local", "bin", "termcast-browser")
		writeFakeRemoteBinary(t, localBin, "v0.1.0")
		shim := writeIsolatedSSHShim(t, remoteHome)
		fix := newReleaseServerFixture(t, "v0.3.0", []byte("new"), false)

		var progress bytes.Buffer
		res, err := SyncRemoteBinary(t.Context(), SyncConfig{
			Host:           "devbox",
			SSHBin:         shim,
			LocalVersion:   "dev",
			ReleaseBaseURL: fix.server.URL,
			AutoUpgrade:    true,
			Progress:       &progress,
		})
		if err != nil {
			t.Fatalf("SyncRemoteBinary(dev) error = %v", err)
		}
		if res.Action != SyncActionNone || res.RemoteBin != localBin {
			t.Fatalf("SyncResult = %+v, want none %s", res, localBin)
		}
		if fix.hits.Load() != 0 {
			t.Fatalf("expected 0 HTTP hits for dev build, got %d", fix.hits.Load())
		}
		if !strings.Contains(progress.String(), "--remote-version") {
			t.Fatalf("progress missing --remote-version hint:\n%s", progress.String())
		}
	})

	t.Run("dev build with missing remote binary prompts for --remote-version", func(t *testing.T) {
		remoteHome := t.TempDir()
		shim := writeIsolatedSSHShim(t, remoteHome)
		_, err := SyncRemoteBinary(t.Context(), SyncConfig{
			Host:         "devbox",
			SSHBin:       shim,
			LocalVersion: "dev",
		})
		if !errors.Is(err, ErrRemoteDevVersionNeeded) {
			t.Fatalf("SyncRemoteBinary(dev missing) error = %v, want ErrRemoteDevVersionNeeded", err)
		}
	})

	t.Run("dev build with explicit --remote-version installs specified tag", func(t *testing.T) {
		remoteHome := t.TempDir()
		shim := writeIsolatedSSHShim(t, remoteHome)
		payload := []byte("#!/bin/sh\necho 'termcast-browser version v0.3.0'\n")
		fix := newReleaseServerFixture(t, "v0.3.0", payload, false)

		var progress bytes.Buffer
		res, err := SyncRemoteBinary(t.Context(), SyncConfig{
			Host:           "devbox",
			SSHBin:         shim,
			LocalVersion:   "dev",
			RemoteVersion:  "v0.3.0",
			ReleaseBaseURL: fix.server.URL,
			Progress:       &progress,
		})
		if err != nil {
			t.Fatalf("SyncRemoteBinary(dev --remote-version) error = %v", err)
		}
		if res.Action != SyncActionInstalled || res.RemoteVersion != "v0.3.0" {
			t.Fatalf("SyncResult = %+v, want installed v0.3.0", res)
		}
	})
}

func TestSyncRemoteBinaryPropagatesSSHProbeFailure(t *testing.T) {
	failSSH := filepath.Join(t.TempDir(), "fail-ssh.sh")
	if err := os.WriteFile(failSSH, []byte("#!/bin/sh\necho 'ssh: Could not resolve hostname' >&2\nexit 255\n"), 0o755); err != nil {
		t.Fatalf("WriteFile(fail-ssh) error = %v", err)
	}

	_, err := SyncRemoteBinary(t.Context(), SyncConfig{
		Host:         "unreachable-host",
		SSHBin:       failSSH,
		LocalVersion: "v0.2.0",
	})
	if err == nil || !strings.Contains(err.Error(), "Could not resolve hostname") {
		t.Fatalf("SyncRemoteBinary(ssh fail) error = %v, want ssh stderr error", err)
	}
}

func TestSyncRemoteBinaryMismatchNoAutoInstallAndReadOnlyPathFallback(t *testing.T) {
	t.Run("mismatch with --no-auto-install skips upgrade with zero HTTP calls", func(t *testing.T) {
		remoteHome := t.TempDir()
		localBin := filepath.Join(remoteHome, ".local", "bin", "termcast-browser")
		writeFakeRemoteBinary(t, localBin, "v0.1.0")
		shim := writeIsolatedSSHShim(t, remoteHome)
		fix := newReleaseServerFixture(t, "v0.2.0", []byte("unused"), false)

		var progress bytes.Buffer
		res, err := SyncRemoteBinary(t.Context(), SyncConfig{
			Host:           "devbox",
			SSHBin:         shim,
			LocalVersion:   "v0.2.0",
			ReleaseBaseURL: fix.server.URL,
			NoAutoInstall:  true,
			Progress:       &progress,
		})
		if err != nil {
			t.Fatalf("SyncRemoteBinary(mismatch --no-auto-install) error = %v", err)
		}
		if res.Action != SyncActionSkipped || res.RemoteBin != localBin {
			t.Fatalf("SyncResult = %+v, want skipped %s", res, localBin)
		}
		if fix.hits.Load() != 0 {
			t.Fatalf("expected 0 HTTP hits with --no-auto-install, got %d", fix.hits.Load())
		}
	})

	t.Run("read-only PATH binary upgrades into ~/.local/bin without sudo", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores directory read-only permissions")
		}
		remoteHome := t.TempDir()
		roDir := filepath.Join(t.TempDir(), "ro-bin")
		roBin := filepath.Join(roDir, "termcast-browser")
		writeFakeRemoteBinary(t, roBin, "v0.1.0")
		if err := os.Chmod(roDir, 0o555); err != nil {
			t.Fatalf("Chmod(roDir) error = %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(roDir, 0o755) })

		trapDir := filepath.Join(t.TempDir(), "trap-bin")
		if err := os.MkdirAll(trapDir, 0o755); err != nil {
			t.Fatalf("MkdirAll(trapDir) error = %v", err)
		}
		sudoMarker := filepath.Join(t.TempDir(), "sudo-called")
		sudoTrap := fmt.Sprintf("#!/bin/sh\necho called > %q\nexit 99\n", sudoMarker)
		if err := os.WriteFile(filepath.Join(trapDir, "sudo"), []byte(sudoTrap), 0o755); err != nil {
			t.Fatalf("WriteFile(sudo trap) error = %v", err)
		}

		shim := writeIsolatedSSHShim(t, remoteHome, trapDir, roDir)
		newPayload := []byte("#!/bin/sh\necho 'termcast-browser version v0.2.0'\n")
		fix := newReleaseServerFixture(t, "v0.2.0", newPayload, false)

		var progress bytes.Buffer
		res, err := SyncRemoteBinary(t.Context(), SyncConfig{
			Host:           "devbox",
			SSHBin:         shim,
			LocalVersion:   "v0.2.0",
			ReleaseBaseURL: fix.server.URL,
			AutoUpgrade:    true,
			Progress:       &progress,
		})
		if err != nil {
			t.Fatalf("SyncRemoteBinary(ro PATH fallback) error = %v\nprogress:\n%s", err, progress.String())
		}

		wantBin := filepath.Join(remoteHome, ".local", "bin", "termcast-browser")
		if res.Action != SyncActionUpgraded || res.RemoteBin != wantBin {
			t.Fatalf("SyncResult = %+v, want upgraded %s", res, wantBin)
		}
		if _, err := os.Stat(sudoMarker); err == nil {
			t.Fatal("remote sync unexpectedly invoked sudo")
		}
	})
}

func TestSyncRemoteBinaryIgnoresHostPathBinary(t *testing.T) {
	hostBinDir := t.TempDir()
	hostBin := filepath.Join(hostBinDir, "termcast-browser")
	writeFakeRemoteBinary(t, hostBin, "v9.9.9")
	t.Setenv("PATH", hostBinDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	remoteHome := t.TempDir()
	shim := writeIsolatedSSHShim(t, remoteHome)

	probe, err := ProbeRemote(t.Context(), SyncConfig{
		Host:   "devbox",
		SSHBin: shim,
	})
	if err != nil {
		t.Fatalf("ProbeRemote() error = %v", err)
	}
	if probe.Exists {
		t.Fatalf("ProbeRemote() leaked host PATH binary: %+v", probe)
	}

	payload := []byte("#!/bin/sh\necho 'termcast-browser version v0.2.0'\n")
	fix := newReleaseServerFixture(t, "v0.2.0", payload, false)
	res, err := SyncRemoteBinary(t.Context(), SyncConfig{
		Host:           "devbox",
		SSHBin:         shim,
		LocalVersion:   "v0.2.0",
		ReleaseBaseURL: fix.server.URL,
	})
	if err != nil {
		t.Fatalf("SyncRemoteBinary() error = %v", err)
	}
	wantPath := filepath.Join(remoteHome, ".local", "bin", "termcast-browser")
	if res.Action != SyncActionInstalled || res.RemoteBin != wantPath {
		t.Fatalf("SyncResult = %+v, want installed %s", res, wantPath)
	}

	rawHost, err := os.ReadFile(hostBin)
	if err != nil || !strings.Contains(string(rawHost), "v9.9.9") {
		t.Fatalf("host PATH binary was modified: got %q, err=%v", rawHost, err)
	}
}
