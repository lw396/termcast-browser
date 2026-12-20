//go:build unix

package e2e

import (
	"bytes"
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

	"github.com/lw396/termcast-browser/internal/ssh"
)

type remoteReleaseFixture struct {
	server *httptest.Server
	hits   atomic.Int32
}

type remoteReleaseOptions struct {
	tag        string
	binaryPath string
	badSHA     bool
	chunkDelay time.Duration
}

func buildVersionedBinary(t *testing.T, ver string) string {
	t.Helper()

	dir, err := os.MkdirTemp("", "tb-e2e-ver-*")
	if err != nil {
		t.Fatalf("MkdirTemp(ver) error = %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	outPath := filepath.Join(dir, "termcast-browser-"+ver)
	ldflags := fmt.Sprintf("-X github.com/lw396/termcast-browser/internal/version.Version=%s", ver)
	cmd := exec.Command("go", "build", "-ldflags", ldflags, "-o", outPath, "..")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build (%s) error = %v\n%s", ver, err, string(out))
	}
	return outPath
}

func newRemoteReleaseFixture(t *testing.T, opts remoteReleaseOptions) *remoteReleaseFixture {
	t.Helper()

	asset, err := ssh.ReleaseAssetName(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Fatalf("ReleaseAssetName() error = %v", err)
	}
	payload, err := os.ReadFile(opts.binaryPath)
	if err != nil {
		t.Fatalf("ReadFile(%s) error = %v", opts.binaryPath, err)
	}
	sum := sha256.Sum256(payload)
	hexSum := hex.EncodeToString(sum[:])
	if opts.badSHA {
		hexSum = strings.Repeat("a", 64)
	}

	fix := &remoteReleaseFixture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fix.hits.Add(1)
		switch r.URL.Path {
		case "/" + opts.tag + "/checksums.txt":
			_, _ = fmt.Fprintf(w, "%s  %s\n", hexSum, asset)
		case "/" + opts.tag + "/" + asset:
			serveHTTPPayload(w, r, httpPayloadOptions{
				payload:    payload,
				chunkDelay: opts.chunkDelay,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	fix.server = srv
	t.Cleanup(srv.Close)
	return fix
}

type httpPayloadOptions struct {
	payload      []byte
	chunkDelay   time.Duration
	stallOnAsset bool
	startedCh    chan struct{}
	releaseCh    chan struct{}
}

func serveHTTPPayload(w http.ResponseWriter, r *http.Request, opts httpPayloadOptions) {
	if opts.stallOnAsset {
		serveStalledPayload(w, r, opts)
		return
	}
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(opts.payload)))
	if opts.chunkDelay <= 0 {
		_, _ = w.Write(opts.payload)
		return
	}
	mid := max(len(opts.payload)/2, 1)
	_, _ = w.Write(opts.payload[:mid])
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	select {
	case <-time.After(opts.chunkDelay):
	case <-r.Context().Done():
		return
	}
	_, _ = w.Write(opts.payload[mid:])
}

func serveStalledPayload(w http.ResponseWriter, r *http.Request, opts httpPayloadOptions) {
	w.Header().Set("Content-Length", "1048576")
	_, _ = w.Write(bytes.Repeat([]byte("x"), 4096))
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	if opts.startedCh != nil {
		select {
		case <-opts.startedCh:
		default:
			close(opts.startedCh)
		}
	}
	select {
	case <-r.Context().Done():
	case <-opts.releaseCh:
	}
}

type remoteSyncEnv struct {
	root       string
	remoteHome string
	remoteData string
	socketPath string
	sshShim    string
	sudoMarker string
	env        []string
}

func newRemoteSyncEnv(t *testing.T, releaseBaseURL string) *remoteSyncEnv {
	t.Helper()

	root, err := os.MkdirTemp("", "tb-remote-sync-*")
	if err != nil {
		t.Fatalf("MkdirTemp() error = %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })

	remoteHome := filepath.Join(root, "remote-home")
	remoteData := filepath.Join(root, "remote-xdg-data")
	trapDir := filepath.Join(root, "trap-bin")
	for _, dir := range []string{remoteHome, remoteData, trapDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("MkdirAll(%s) error = %v", dir, err)
		}
	}

	sudoMarker := filepath.Join(root, "sudo-called")
	sudoTrap := fmt.Sprintf("#!/bin/sh\necho called > %q\nexit 99\n", sudoMarker)
	if err := os.WriteFile(filepath.Join(trapDir, "sudo"), []byte(sudoTrap), 0o755); err != nil {
		t.Fatalf("WriteFile(sudo trap) error = %v", err)
	}

	nonLoginPath := trapDir + ":" + sanitizeRemotePath(os.Getenv("PATH"))
	sshShim := writeRemoteSyncSSHShim(t, remoteShimSpec{
		dir:        root,
		remoteHome: remoteHome,
		remoteData: remoteData,
		remotePath: nonLoginPath,
	})
	sockPath := filepath.Join(root, "remote-daemon.sock")

	h := &Harness{SocketPath: sockPath}
	t.Cleanup(h.StopDaemon)

	env := replaceEnvVars(os.Environ(), map[string]string{
		ssh.EnvReleaseBaseURL: releaseBaseURL,
		ssh.EnvBaseURL:        "",
		"TERMCAST_CDP_ADDR":   "127.0.0.1:0",
	})
	return &remoteSyncEnv{
		root:       root,
		remoteHome: remoteHome,
		remoteData: remoteData,
		socketPath: sockPath,
		sshShim:    sshShim,
		sudoMarker: sudoMarker,
		env:        env,
	}
}

func (e *remoteSyncEnv) remoteLocalBin() string {
	return filepath.Join(e.remoteHome, ".local", "bin", "termcast-browser")
}

func (e *remoteSyncEnv) installRemoteBinaryCopy(t *testing.T, srcBin string) {
	t.Helper()
	dst := e.remoteLocalBin()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatalf("MkdirAll(%s) error = %v", filepath.Dir(dst), err)
	}
	data, err := os.ReadFile(srcBin)
	if err != nil {
		t.Fatalf("ReadFile(%s) error = %v", srcBin, err)
	}
	if err := os.WriteFile(dst, data, 0o755); err != nil {
		t.Fatalf("WriteFile(%s) error = %v", dst, err)
	}
}

func (e *remoteSyncEnv) readRemoteBinaryVersion(t *testing.T) string {
	t.Helper()
	out, err := exec.Command(e.remoteLocalBin(), "--version").CombinedOutput()
	if err != nil {
		t.Fatalf("%s --version error = %v\n%s", e.remoteLocalBin(), err, string(out))
	}
	return ssh.ParseVersionOutput(string(out))
}

func (e *remoteSyncEnv) startRemoteDaemon(t *testing.T, binPath string) int {
	t.Helper()
	cmd := exec.Command(binPath,
		"serve",
		"--socket", e.socketPath,
		"--user-data-dir", filepath.Join(e.root, "profile"),
	)
	cmd.Env = replaceEnvVars(os.Environ(), map[string]string{
		"HOME":              e.remoteHome,
		"XDG_DATA_HOME":     e.remoteData,
		"TERMCAST_CDP_ADDR": "127.0.0.1:0",
	})
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start remote serve error = %v", err)
	}
	t.Cleanup(func() {
		(&Harness{SocketPath: e.socketPath}).StopDaemon()
		_ = cmd.Wait()
	})

	h := &Harness{SocketPath: e.socketPath}
	if err := h.WaitForSocket(t.Context(), 15*time.Second); err != nil {
		t.Fatalf("WaitForSocket() error = %v\nstderr=%s", err, stderr.String())
	}
	pid := h.DaemonPID()
	if pid <= 0 {
		t.Fatal("failed to locate started remote Host Daemon PID")
	}
	return pid
}

type remoteShimSpec struct {
	dir        string
	remoteHome string
	remoteData string
	remotePath string
}

func writeRemoteSyncSSHShim(t *testing.T, spec remoteShimSpec) string {
	t.Helper()
	path := filepath.Join(spec.dir, "remote-sync-ssh-shim.sh")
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
export XDG_DATA_HOME=%q
export PATH=%q
export TERMCAST_CDP_ADDR="127.0.0.1:0"
exec /bin/sh -c "exec $*"
`, spec.remoteHome, spec.remoteData, spec.remotePath)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile(remote-sync-ssh-shim) error = %v", err)
	}
	return path
}

func sanitizeRemotePath(pathEnv string) string {
	var kept []string
	for entry := range strings.SplitSeq(pathEnv, ":") {
		if entry == "" || strings.HasSuffix(entry, "/.local/bin") {
			continue
		}
		if _, err := os.Stat(filepath.Join(entry, "termcast-browser")); err == nil {
			continue
		}
		kept = append(kept, entry)
	}
	return strings.Join(kept, ":")
}
