package rtc

import (
	"context"
	"errors"

	"github.com/lw396/termcast-browser/internal/protocol"
)

var ErrNotImplemented = errors.New("rtc: not implemented")

type ServerConfig struct {
	ListenAddr string
	UDPPort    int
	NAT1To1IPs []string
}

type AcceptedSession struct {
	Response protocol.HandshakeResponse
	Session  Session
}

type Server struct {
	cfg ServerConfig
}

func NewServer(cfg ServerConfig) (*Server, error) {
	return &Server{cfg: cfg}, nil
}

func (s *Server) AcceptOffer(_ context.Context, _ protocol.HandshakeRequest) (AcceptedSession, error) {
	return AcceptedSession{}, ErrNotImplemented
}

func (s *Server) Close() error {
	return nil
}
