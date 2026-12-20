package ssh

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestBuildArgs(t *testing.T) {
	t.Run("disables PTY and escape char with default remote binary", func(t *testing.T) {
		args, err := BuildArgs(ConnectConfig{
			Host: "devbox",
		})
		if err != nil {
			t.Fatalf("BuildArgs() error = %v", err)
		}
		want := []string{"-T", "-e", "none", "--", "devbox", "termcast-browser", "connect"}
		if !slices.Equal(args, want) {
			t.Fatalf("BuildArgs() = %q, want %q", args, want)
		}
	})

	t.Run("includes socket and quotes paths with spaces and single quotes", func(t *testing.T) {
		args, err := BuildArgs(ConnectConfig{
			Host:       "prod-box",
			RemoteBin:  "/opt/my bin/termcast-browser",
			SocketPath: "/tmp/o'reilly/d.sock",
		})
		if err != nil {
			t.Fatalf("BuildArgs() error = %v", err)
		}
		want := []string{
			"-T", "-e", "none",
			"--", "prod-box",
			"'/opt/my bin/termcast-browser'", "connect",
			"--socket", `'/tmp/o'\''reilly/d.sock'`,
		}
		if !slices.Equal(args, want) {
			t.Fatalf("BuildArgs() = %q, want %q", args, want)
		}
	})

	t.Run("appends --no-auto-install when disabled", func(t *testing.T) {
		args, err := BuildArgs(ConnectConfig{
			Host:          "devbox",
			NoAutoInstall: true,
		})
		if err != nil {
			t.Fatalf("BuildArgs() error = %v", err)
		}
		want := []string{"-T", "-e", "none", "--", "devbox", "termcast-browser", "connect", "--no-auto-install"}
		if !slices.Equal(args, want) {
			t.Fatalf("BuildArgs() = %q, want %q", args, want)
		}
	})

	t.Run("rejects empty host", func(t *testing.T) {
		if _, err := BuildArgs(ConnectConfig{}); err == nil {
			t.Fatal("BuildArgs(empty host) error = nil, want error")
		}
	})
}

func TestConnectStreamsStdioViaSSHBinSeam(t *testing.T) {
	tmpDir := t.TempDir()
	argsFile := filepath.Join(tmpDir, "args.txt")
	helperPath := filepath.Join(tmpDir, "fake-ssh.sh")

	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + argsFile + "'\necho 'ssh-notice' >&2\ncat\n"
	if err := os.WriteFile(helperPath, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile(fake-ssh) error = %v", err)
	}

	pipe, err := Connect(t.Context(), ConnectConfig{
		Host: "remote-dev", SSHBin: helperPath, RemoteBin: "/usr/local/bin/termcast-browser", SocketPath: "/tmp/test.sock",
	})
	if err != nil {
		t.Fatalf("Connect() error = %v", err)
	}

	payload := []byte("hello-binary-\x00\xff-stream")
	if _, err := pipe.Write(payload); err != nil {
		t.Fatalf("pipe.Write() error = %v", err)
	}
	if err := pipe.stdin.Close(); err != nil {
		t.Fatalf("stdin.Close() error = %v", err)
	}
	if got, err := io.ReadAll(pipe); err != nil || string(got) != string(payload) {
		t.Fatalf("io.ReadAll(pipe) = (%q, %v), want %q", got, err, payload)
	}
	if err := pipe.Close(); err != nil {
		t.Fatalf("pipe.Close() error = %v", err)
	}
	if !strings.Contains(pipe.Stderr(), "ssh-notice") {
		t.Fatalf("pipe.Stderr() = %q, want ssh-notice", pipe.Stderr())
	}

	rawArgs, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("ReadFile(args) error = %v", err)
	}
	gotArgs := strings.Split(strings.TrimSpace(string(rawArgs)), "\n")
	wantArgs := []string{"-T", "-e", "none", "--", "remote-dev", "/usr/local/bin/termcast-browser", "connect", "--socket", "/tmp/test.sock"}
	if !slices.Equal(gotArgs, wantArgs) {
		t.Fatalf("SSHBin received args %q, want %q", gotArgs, wantArgs)
	}
}

func TestConnectForwardsLiveStderrUntilStopped(t *testing.T) {
	tmpDir := t.TempDir()
	helperPath := filepath.Join(tmpDir, "fake-ssh-progress.sh")

	script := "#!/bin/sh\necho '[1/1] Downloading Chrome 50%' >&2\nread -r line\necho 'late-stderr-after-canvas' >&2\n"
	if err := os.WriteFile(helperPath, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile(fake-ssh) error = %v", err)
	}

	live := &syncBuffer{}
	pipe, err := Connect(t.Context(), ConnectConfig{
		Host:       "remote-dev",
		SSHBin:     helperPath,
		LiveStderr: live,
	})
	if err != nil {
		t.Fatalf("Connect() error = %v", err)
	}
	defer pipe.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(live.String(), "Downloading Chrome 50%") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !strings.Contains(live.String(), "Downloading Chrome 50%") {
		t.Fatalf("live stderr = %q, want Downloading Chrome 50%%", live.String())
	}
	pipe.StopLiveStderr()
	_, _ = pipe.Write([]byte("go\n"))
	_ = pipe.stdin.Close()
	_, _ = io.ReadAll(pipe)
	_ = pipe.Close()

	if !strings.Contains(pipe.Stderr(), "late-stderr-after-canvas") {
		t.Fatalf("captured stderr = %q, want late-stderr-after-canvas", pipe.Stderr())
	}
	if strings.Contains(live.String(), "late-stderr-after-canvas") {
		t.Fatalf("live stderr leaked after StopLiveStderr(): %q", live.String())
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
