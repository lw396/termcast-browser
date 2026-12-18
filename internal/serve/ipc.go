package serve

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
)

var ErrNotImplemented = errors.New("serve: not implemented")

func DefaultSocketPath() string {
	if runtimeDir := os.Getenv("XDG_RUNTIME_DIR"); runtimeDir != "" {
		return filepath.Join(runtimeDir, "termcast-browser.sock")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("termcast-browser-%d.sock", os.Getuid()))
}

func DefaultProfileDir() string {
	if dataHome := os.Getenv("XDG_DATA_HOME"); dataHome != "" {
		return filepath.Join(dataHome, "termcast-browser", "profile")
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), fmt.Sprintf("termcast-browser-%d-profile", os.Getuid()))
	}
	return filepath.Join(homeDir, ".local", "share", "termcast-browser", "profile")
}

type SessionHandler func(ctx context.Context, conn net.Conn) error

type IPCServer struct {
	socketPath string
}

func NewIPCServer(socketPath string) *IPCServer {
	return &IPCServer{socketPath: socketPath}
}

func (s *IPCServer) Serve(_ context.Context, _ SessionHandler) error {
	return ErrNotImplemented
}

func (s *IPCServer) Close() error {
	return nil
}

func DialSocket(_ context.Context, _ string) (net.Conn, error) {
	return nil, ErrNotImplemented
}
