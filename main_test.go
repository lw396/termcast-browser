package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestBuildVersionFlagWithLDFlags(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping binary build test in short mode")
	}

	tmpDir := t.TempDir()
	defaultBin := filepath.Join(tmpDir, "termcast-default")
	buildBinary(t, defaultBin, "")
	if got := runBinaryVersion(t, defaultBin); got != "termcast-browser version dev" {
		t.Fatalf("default --version = %q, want %q", got, "termcast-browser version dev")
	}

	injectedBin := filepath.Join(tmpDir, "termcast-injected")
	ldflags := strings.Join([]string{
		"-X github.com/lw396/termcast-browser/internal/version.Version=v0.2.0-test",
		"-X github.com/lw396/termcast-browser/internal/version.Commit=deadbeef",
		"-X github.com/lw396/termcast-browser/internal/version.Date=2026-01-02T03:04:05Z",
	}, " ")
	buildBinary(t, injectedBin, ldflags)

	want := "termcast-browser version v0.2.0-test (commit deadbeef, built 2026-01-02T03:04:05Z)"
	if got := runBinaryVersion(t, injectedBin); got != want {
		t.Fatalf("injected --version = %q, want %q", got, want)
	}
}

func TestInstallScriptSyntax(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "sh", "-n", "install.sh")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sh -n install.sh failed: %v\n%s", err, out)
	}
}

func TestInstallScriptDefaultDirAndChecksum(t *testing.T) {
	asset := fmt.Sprintf("termcast-browser-%s-%s", runtime.GOOS, runtime.GOARCH)
	payload := []byte("#!/bin/sh\necho termcast-browser-v1\n")
	srv := newMockReleaseServer(t, map[string][]byte{
		asset:           payload,
		"checksums.txt": formatChecksums(map[string][]byte{asset: payload}),
	})
	homeDir := t.TempDir()

	out, err := runInstallScript(t, []string{
		"HOME=" + homeDir,
		"TERMCAST_BASE_URL=" + srv.URL,
	})
	if err != nil {
		t.Fatalf("install.sh failed: %v\n%s", err, out)
	}

	target := filepath.Join(homeDir, ".local", "bin", "termcast-browser")
	assertInstalledExecutable(t, target, payload)
	assertNoStagingFiles(t, filepath.Dir(target))
}

func TestInstallScriptAtomicUpgrade(t *testing.T) {
	asset := fmt.Sprintf("termcast-browser-%s-%s", runtime.GOOS, runtime.GOARCH)
	payloadV1 := []byte("#!/bin/sh\necho termcast-browser-v1\n")
	payloadV2 := []byte("#!/bin/sh\necho termcast-browser-v2\n")
	srv := newMockReleaseServer(t, map[string][]byte{
		asset:           payloadV2,
		"checksums.txt": formatChecksums(map[string][]byte{asset: payloadV2}),
	})

	installDir := t.TempDir()
	target := filepath.Join(installDir, "termcast-browser")
	if err := os.WriteFile(target, payloadV1, 0o755); err != nil {
		t.Fatalf("seed existing binary: %v", err)
	}

	out, err := runInstallScript(t, []string{
		"TERMCAST_BASE_URL=" + srv.URL,
		"TERMCAST_INSTALL_DIR=" + installDir,
	})
	if err != nil {
		t.Fatalf("install.sh upgrade failed: %v\n%s", err, out)
	}

	assertInstalledExecutable(t, target, payloadV2)
	assertNoStagingFiles(t, installDir)
}

func TestInstallScriptRejectsChecksumMismatch(t *testing.T) {
	asset := fmt.Sprintf("termcast-browser-%s-%s", runtime.GOOS, runtime.GOARCH)
	payloadV1 := []byte("#!/bin/sh\necho termcast-browser-v1\n")
	payloadV2 := []byte("#!/bin/sh\necho termcast-browser-v2\n")
	srv := newMockReleaseServer(t, map[string][]byte{
		asset:           payloadV2,
		"checksums.txt": formatChecksums(map[string][]byte{asset: payloadV1}),
	})

	installDir := t.TempDir()
	target := filepath.Join(installDir, "termcast-browser")
	if err := os.WriteFile(target, payloadV1, 0o755); err != nil {
		t.Fatalf("seed existing binary: %v", err)
	}

	out, err := runInstallScript(t, []string{
		"TERMCAST_BASE_URL=" + srv.URL,
		"TERMCAST_INSTALL_DIR=" + installDir,
	})
	if err == nil {
		t.Fatalf("install.sh with mismatched sha256 succeeded, want error:\n%s", out)
	}
	if !strings.Contains(out, "SHA256 mismatch") {
		t.Fatalf("mismatch error output = %q, want SHA256 mismatch", out)
	}

	assertInstalledExecutable(t, target, payloadV1)
	assertNoStagingFiles(t, installDir)
}

func TestInstallScriptMapsDarwinArm64(t *testing.T) {
	asset := "termcast-browser-darwin-arm64"
	payload := []byte("darwin-arm64-binary-bytes\n")
	srv := newMockReleaseServer(t, map[string][]byte{
		asset:           payload,
		"checksums.txt": formatChecksums(map[string][]byte{asset: payload}),
	})
	installDir := t.TempDir()

	out, err := runInstallScript(t, []string{
		"TERMCAST_BASE_URL=" + srv.URL,
		"TERMCAST_INSTALL_DIR=" + installDir,
		"TERMCAST_OS=Darwin",
		"TERMCAST_ARCH=arm64",
	})
	if err != nil {
		t.Fatalf("install.sh darwin/arm64 failed: %v\n%s", err, out)
	}

	assertInstalledExecutable(t, filepath.Join(installDir, "termcast-browser"), payload)
}

func TestInstallScriptErrorHandling(t *testing.T) {
	asset := fmt.Sprintf("termcast-browser-%s-%s", runtime.GOOS, runtime.GOARCH)
	payload := []byte("#!/bin/sh\necho termcast-browser-v1\n")
	srv := newMockReleaseServer(t, map[string][]byte{
		asset:           payload,
		"checksums.txt": []byte("0000000000000000000000000000000000000000000000000000000000000000  other-file\n"),
	})
	installDir := t.TempDir()

	if out, err := runInstallScript(t, []string{
		"TERMCAST_BASE_URL=" + srv.URL,
		"TERMCAST_INSTALL_DIR=" + installDir,
	}); err == nil || !strings.Contains(out, "checksum entry not found") {
		t.Fatalf("missing checksum entry: err=%v out=%q, want checksum entry not found error", err, out)
	}

	if out, err := runInstallScript(t, []string{
		"TERMCAST_BASE_URL=" + srv.URL,
		"TERMCAST_INSTALL_DIR=" + installDir,
		"TERMCAST_OS=Plan9",
	}); err == nil || !strings.Contains(out, "unsupported OS") {
		t.Fatalf("unsupported OS: err=%v out=%q, want unsupported OS error", err, out)
	}

	if out, err := runInstallScript(t, []string{
		"TERMCAST_BASE_URL=" + srv.URL,
		"TERMCAST_INSTALL_DIR=" + installDir,
		"TERMCAST_ARCH=mips64",
	}); err == nil || !strings.Contains(out, "unsupported architecture") {
		t.Fatalf("unsupported arch: err=%v out=%q, want unsupported architecture error", err, out)
	}
}

func TestReleaseWorkflowCoversFourPlatforms(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatalf("read release workflow: %v", err)
	}
	content := string(data)

	required := []string{
		"v*",
		"CGO_ENABLED=0",
		"linux/amd64",
		"linux/arm64",
		"darwin/amd64",
		"darwin/arm64",
		"github.com/lw396/termcast-browser/internal/version.Version",
		"github.com/lw396/termcast-browser/internal/version.Commit",
		"checksums.txt",
	}
	for _, token := range required {
		if !strings.Contains(content, token) {
			t.Errorf(".github/workflows/release.yml missing required token %q", token)
		}
	}
}

func buildBinary(t *testing.T, outPath, ldflags string) {
	t.Helper()
	args := []string{"build"}
	if ldflags != "" {
		args = append(args, "-ldflags", ldflags)
	}
	args = append(args, "-o", outPath, ".")

	cmd := exec.CommandContext(t.Context(), "go", args...)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, out)
	}
}

func runBinaryVersion(t *testing.T, binPath string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), binPath, "--version")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s --version failed: %v\n%s", binPath, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newMockReleaseServer(t *testing.T, files map[string][]byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		body, ok := files[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func formatChecksums(files map[string][]byte) []byte {
	var b strings.Builder
	for name, data := range files {
		sum := sha256.Sum256(data)
		fmt.Fprintf(&b, "%s  %s\n", hex.EncodeToString(sum[:]), name)
	}
	return []byte(b.String())
}

func runInstallScript(t *testing.T, extraEnv []string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "sh", "install.sh")
	cmd.Env = append(os.Environ(), extraEnv...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func assertInstalledExecutable(t *testing.T, path string, want []byte) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("%s mode = %o, want executable", path, info.Mode().Perm())
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if string(got) != string(want) {
		t.Fatalf("installed bytes mismatch: got %q, want %q", got, want)
	}
}

func assertNoStagingFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir %s: %v", dir, err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".termcast-browser.") {
			t.Fatalf("leftover staging file found in %s: %s", dir, entry.Name())
		}
	}
}
