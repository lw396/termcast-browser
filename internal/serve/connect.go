package serve

import (
	"cmp"
	"context"
	"io"
)

type ConnectConfig struct {
	SocketPath string
	AutoStart  bool
	DaemonArgs []string
	Stdin      io.Reader
	Stdout     io.Writer
}

func RunConnect(_ context.Context, cfg ConnectConfig) error {
	cfg.SocketPath = cmp.Or(cfg.SocketPath, DefaultSocketPath())
	return ErrNotImplemented
}
