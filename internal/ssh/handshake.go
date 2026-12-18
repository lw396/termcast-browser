package ssh

import (
	"context"
	"errors"

	"github.com/lw396/termcast-browser/internal/protocol"
)

var ErrNotImplemented = errors.New("ssh: not implemented")

type HandshakeConfig struct {
	Host       string
	SSHBin     string
	RemoteBin  string
	SocketPath string
	ExtraArgs  []string
}

func Handshake(_ context.Context, _ HandshakeConfig, _ protocol.HandshakeRequest) (protocol.HandshakeResponse, error) {
	return protocol.HandshakeResponse{}, ErrNotImplemented
}
