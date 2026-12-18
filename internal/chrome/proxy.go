package chrome

import (
	"context"

	"github.com/lw396/termcast-browser/internal/protocol"
)

type ProxyConfig struct {
	ListenAddr    string
	UpstreamAddr  string
	DefaultSpace  string
}

type Proxy struct {
	cfg ProxyConfig
}

func NewProxy(cfg ProxyConfig) *Proxy {
	return &Proxy{cfg: cfg}
}

func (p *Proxy) Serve(_ context.Context) error {
	return ErrNotImplemented
}

func (p *Proxy) SetAgentPaused(_ string, _ bool) error {
	return ErrNotImplemented
}

func (p *Proxy) WorkspaceState() protocol.WorkspaceState {
	return protocol.WorkspaceState{}
}

func (p *Proxy) Close() error {
	return nil
}
