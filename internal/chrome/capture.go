package chrome

import (
	"context"
	"time"
)

type CapturedFrame struct {
	Width     int
	Height    int
	Format    string
	Data      []byte
	Timestamp time.Duration
}

func (c *Client) StartCapture(_ context.Context) (<-chan CapturedFrame, error) {
	return nil, ErrNotImplemented
}
