package transport

import (
	"context"

	"github.com/lw396/termcast-browser/internal/protocol"
)

type QUICServerConfig struct {
	ListenAddr string
	UDPPort    int
}

type QUICServer struct {
	cfg QUICServerConfig
}

func NewQUICServer(cfg QUICServerConfig) (*QUICServer, error) {
	return &QUICServer{cfg: cfg}, nil
}

func (s *QUICServer) IssueHint() (protocol.QUICHint, error) {
	return protocol.QUICHint{}, ErrNotImplemented
}

func (s *QUICServer) Close() error {
	return nil
}

func DialQUIC(_ context.Context, _ protocol.QUICHint) (Session, error) {
	return nil, ErrNotImplemented
}
