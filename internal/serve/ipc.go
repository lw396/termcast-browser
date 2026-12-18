package serve

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lw396/termcast-browser/internal/protocol"
)

var ErrNotImplemented = errors.New("serve: not implemented")

func DefaultSocketPath() string {
	if runtimeDir := os.Getenv("XDG_RUNTIME_DIR"); runtimeDir != "" {
		return filepath.Join(runtimeDir, "termcast-browser.sock")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("termcast-browser-%d.sock", os.Getuid()))
}

type HandshakeHandler func(ctx context.Context, req protocol.HandshakeRequest) (protocol.HandshakeResponse, error)

type IPCServer struct {
	socketPath string
}

func NewIPCServer(socketPath string) *IPCServer {
	return &IPCServer{socketPath: socketPath}
}

func (s *IPCServer) Serve(_ context.Context, _ HandshakeHandler) error {
	return ErrNotImplemented
}

func (s *IPCServer) Close() error {
	return nil
}

func ExchangeOverSocket(_ context.Context, _ string, _ protocol.HandshakeRequest) (protocol.HandshakeResponse, error) {
	return protocol.HandshakeResponse{}, ErrNotImplemented
}
