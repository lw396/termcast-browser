package ssh

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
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

	t.Run("includes socket, extra args, and quotes paths with spaces", func(t *testing.T) {
		args, err := BuildArgs(ConnectConfig{
			Host:       "prod-box",
			RemoteBin:  "/opt/my bin/termcast-browser",
			SocketPath: "/tmp/my socket/d.sock",
			ExtraArgs:  []string{"-J", "bastion"},
		})
		if err != nil {
			t.Fatalf("BuildArgs() error = %v", err)
		}
		want := []string{
			"-T", "-e", "none",
			"-J", "bastion",
			"--", "prod-box",
			"'/opt/my bin/termcast-browser'", "connect",
			"--socket", "'/tmp/my socket/d.sock'",
		}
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
	ctx := t.Context()
	tmpDir := t.TempDir()
	argsFile := filepath.Join(tmpDir, "args.txt")
	helperPath := filepath.Join(tmpDir, "fake-ssh.sh")

	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + argsFile + "'\necho 'ssh-notice' >&2\ncat\n"
	if err := os.WriteFile(helperPath, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile(fake-ssh) error = %v", err)
	}

	pipe, err := Connect(ctx, ConnectConfig{
		Host:       "remote-dev",
		SSHBin:     helperPath,
		RemoteBin:  "/usr/local/bin/termcast-browser",
		SocketPath: "/tmp/test.sock",
	})
	if err != nil {
		t.Fatalf("Connect() error = %v", err)
	}

	payload := []byte("hello-binary-\x00\xff-stream")
	if _, err := pipe.Stdin.Write(payload); err != nil {
		t.Fatalf("Stdin.Write() error = %v", err)
	}
	if err := pipe.Stdin.Close(); err != nil {
		t.Fatalf("Stdin.Close() error = %v", err)
	}

	got, err := io.ReadAll(pipe.Stdout)
	if err != nil {
		t.Fatalf("ReadAll(Stdout) error = %v", err)
	}
	if string(got) != string(payload) {
		t.Fatalf("echoed bytes = %q, want %q", got, payload)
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
