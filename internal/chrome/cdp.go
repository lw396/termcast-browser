package chrome

import "context"

type Client struct {
	cdpAddr string
}

func NewClient(cdpAddr string) *Client {
	return &Client{cdpAddr: cdpAddr}
}

func (c *Client) Connect(_ context.Context) error {
	return ErrNotImplemented
}

func (c *Client) Close() error {
	return nil
}
