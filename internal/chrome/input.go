package chrome

import (
	"context"

	"github.com/lw396/termcast-browser/internal/protocol"
)

func (c *Client) DispatchMouse(_ context.Context, _ protocol.MouseEvent) error {
	return ErrNotImplemented
}

func (c *Client) DispatchKey(_ context.Context, _ protocol.KeyEvent) error {
	return ErrNotImplemented
}

func (c *Client) SetViewport(_ context.Context, _ protocol.ResizeEvent) error {
	return ErrNotImplemented
}
