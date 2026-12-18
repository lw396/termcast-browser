package ssh

import (
	"context"
	"errors"
	"io"
)

var ErrNotImplemented = errors.New("ssh: not implemented")

type ConnectConfig struct {
	Host       string
	SSHBin     string
	RemoteBin  string
	SocketPath string
	ExtraArgs  []string
}

type Pipe struct {
	Stdout io.ReadCloser
	Stdin  io.WriteCloser
	Close  func() error
}

func Connect(_ context.Context, _ ConnectConfig) (*Pipe, error) {
	return nil, ErrNotImplemented
}
