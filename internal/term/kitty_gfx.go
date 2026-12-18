package term

import "io"

type Renderer struct {
	out io.Writer
}

func NewRenderer(out io.Writer) *Renderer {
	return &Renderer{out: out}
}

func (r *Renderer) RenderRGBA(_, _ int, _ []byte) error {
	return ErrNotImplemented
}

func (r *Renderer) Clear() error {
	return ErrNotImplemented
}

func (r *Renderer) Close() error {
	return nil
}
