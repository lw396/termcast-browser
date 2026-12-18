package term

import (
	"errors"
	"io"
)

var ErrNotImplemented = errors.New("term: not implemented")

type Terminal struct {
	in  io.Reader
	out io.Writer
}

func Open(in io.Reader, out io.Writer) (*Terminal, error) {
	return &Terminal{in: in, out: out}, ErrNotImplemented
}

func (t *Terminal) Close() error {
	return nil
}
