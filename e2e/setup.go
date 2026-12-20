//go:build linux

package e2e

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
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
	"sync/atomic"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/setup"
)

type setupFixture struct {
	server      *httptest.Server
	hits        atomic.Int32
	chromeZip   []byte
	chromeSum   string
	ffmpegBytes []byte
	ffmpegSum   string
}

type setupFixtureOptions struct {
	chromeScript string
	ffmpegScript string
	badChromeSHA bool
	badFFmpegSHA bool
	chunkDelay   time.Duration
	stallOnAsset bool
	startedCh    chan struct{}
	releaseCh    chan struct{}
}

func newSetupFixture(t *testing.T, opts setupFixtureOptions) *setupFixture {
	t.Helper()

	platform, err := setup.ChromePlatform(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Fatalf("ChromePlatform() error = %v", err)
	}
	ffmpegAsset, err := setup.FFmpegAssetName(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Fatalf("FFmpegAssetName() error = %v", err)
	}

	fix := buildSetupFixtureArtifacts(t, platform, opts)
	startSetupFixtureServer(t, fix, setupServerSpec{
		platform:    platform,
		ffmpegAsset: ffmpegAsset,
		opts:        opts,
	})
	return fix
}

func buildSetupFixtureArtifacts(t *testing.T, platform string, opts setupFixtureOptions) *setupFixture {
	t.Helper()
	chromeScript := cmp.Or(opts.chromeScript, "#!/bin/sh\necho fake-chrome\n")
	ffmpegScript := cmp.Or(opts.ffmpegScript, "#!/bin/sh\necho fake-ffmpeg\n")

	chromeZip := buildE2EZip(t, map[string]string{
		fmt.Sprintf("chrome-%s/chrome", platform): chromeScript,
	})
	chromeSum := sha256String(chromeZip)
	if opts.badChromeSHA {
		chromeSum = strings.Repeat("a", 64)
	}

	ffmpegBytes := []byte(ffmpegScript)
	ffmpegSum := sha256String(ffmpegBytes)
	if opts.badFFmpegSHA {
		ffmpegSum = strings.Repeat("b", 64)
	}

	return &setupFixture{
		chromeZip:   chromeZip,
		chromeSum:   chromeSum,
		ffmpegBytes: ffmpegBytes,
		ffmpegSum:   ffmpegSum,
	}
}

type setupServerSpec struct {
	platform    string
	ffmpegAsset string
	opts        setupFixtureOptions
}

func startSetupFixtureServer(t *testing.T, fix *setupFixture, spec setupServerSpec) {
	t.Helper()
	var baseURL string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fix.hits.Add(1)
		switch r.URL.Path {
		case "/cft/last-known-good-versions-with-downloads.json":
			_, _ = fmt.Fprintf(w, `{"channels":{"Stable":{"version":"131.0.6778.204","downloads":{"chrome":[{"platform":%q,"url":"%s/cft/chrome.zip","sha256":%q}]}}}}`,
				spec.platform, baseURL, fix.chromeSum)
		case "/cft/chrome.zip":
			serveHTTPPayload(w, r, payloadOptsForSetup(fix.chromeZip, spec.opts))
		case "/ffmpeg/checksums.txt":
			_, _ = fmt.Fprintf(w, "%s  %s\n", fix.ffmpegSum, spec.ffmpegAsset)
		case "/ffmpeg/" + spec.ffmpegAsset:
			serveHTTPPayload(w, r, payloadOptsForSetup(fix.ffmpegBytes, spec.opts))
		default:
			http.NotFound(w, r)
		}
	}))
	baseURL = "http://" + srv.Listener.Addr().String()
	srv.Start()
	fix.server = srv
	t.Cleanup(fix.server.Close)
}

func payloadOptsForSetup(payload []byte, opts setupFixtureOptions) httpPayloadOptions {
	return httpPayloadOptions{
		payload:      payload,
		chunkDelay:   opts.chunkDelay,
		stallOnAsset: opts.stallOnAsset,
		startedCh:    opts.startedCh,
		releaseCh:    opts.releaseCh,
	}
}

func buildE2EZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		hdr := &zip.FileHeader{Name: name, Method: zip.Deflate}
		hdr.SetMode(0o755)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("zip CreateHeader(%s) error = %v", name, err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatalf("zip Write(%s) error = %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip Close() error = %v", err)
	}
	return buf.Bytes()
}

func sha256String(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

type isolatedSetupEnv struct {
	root       string
	homeDir    string
	dataHome   string
	runtimeDir string
	binDir     string
	env        []string
}

func newIsolatedSetupEnv(t *testing.T, chromeBaseURL, ffmpegBaseURL string) *isolatedSetupEnv {
	t.Helper()
	root, err := os.MkdirTemp("", "tb-setup-*")
	if err != nil {
		t.Fatalf("MkdirTemp() error = %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	homeDir := filepath.Join(root, "home")
	dataHome := filepath.Join(root, "xdg-data")
	runtimeDir := filepath.Join(root, "xdg-runtime")
	binDir := filepath.Join(root, "bin")
	pwDir := filepath.Join(root, "empty-pw")

	for _, dir := range []string{homeDir, dataHome, runtimeDir, binDir, pwDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("MkdirAll(%s) error = %v", dir, err)
		}
	}

	env := replaceEnvVars(os.Environ(), map[string]string{
		"HOME":                     homeDir,
		"XDG_DATA_HOME":            dataHome,
		"XDG_RUNTIME_DIR":          runtimeDir,
		"PATH":                     binDir,
		"PLAYWRIGHT_BROWSERS_PATH": pwDir,
		"TERMCAST_CDP_ADDR":        "127.0.0.1:0",
		setup.EnvChromeBaseURL:     chromeBaseURL,
		setup.EnvFFmpegBaseURL:     ffmpegBaseURL,
	})
	return &isolatedSetupEnv{
		root:       root,
		homeDir:    homeDir,
		dataHome:   dataHome,
		runtimeDir: runtimeDir,
		binDir:     binDir,
		env:        env,
	}
}

func (e *isolatedSetupEnv) runBinary(ctx context.Context, binaryPath string, args ...string) (CommandResult, error) {
	cmd := exec.CommandContext(ctx, binaryPath, args...)
	cmd.Env = e.env
	return runCommand(cmd)
}

func writeRemoteEnvSSHShim(t *testing.T, dir, remoteDataHome string) string {
	t.Helper()
	path := filepath.Join(dir, "remote-ssh-shim.sh")
	script := fmt.Sprintf(`#!/bin/sh
while [ "$#" -gt 0 ]; do
  if [ "$1" = "--" ]; then
    shift
    break
  fi
  shift
done
shift
export XDG_DATA_HOME=%q
exec /bin/sh -c "exec $*"
`, remoteDataHome)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile(remote-ssh-shim) error = %v", err)
	}
	return path
}
