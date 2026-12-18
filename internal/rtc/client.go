package rtc

import (
	"context"

	"github.com/lw396/termcast-browser/internal/protocol"
)

type ClientConfig struct {
	PreferredCodecs []string
}

type Client struct {
	cfg ClientConfig
}

func NewClient(cfg ClientConfig) *Client {
	return &Client{cfg: cfg}
}

func (c *Client) CreateOffer(_ context.Context) (string, error) {
	return "", ErrNotImplemented
}

func (c *Client) AcceptAnswer(_ context.Context, _ protocol.HandshakeResponse) (Session, error) {
	return nil, ErrNotImplemented
}

func (c *Client) Close() error {
	return nil
}
