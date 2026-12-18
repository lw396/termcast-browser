package serve

import (
	"cmp"
	"context"
	"io"
)

type HandshakeConfig struct {
	SocketPath string
	AutoStart  bool
	DaemonArgs []string
	Stdin      io.Reader
	Stdout     io.Writer
}

func RunHandshake(_ context.Context, cfg HandshakeConfig) error {
	cfg.SocketPath = cmp.Or(cfg.SocketPath, DefaultSocketPath())
	return ErrNotImplemented
}
