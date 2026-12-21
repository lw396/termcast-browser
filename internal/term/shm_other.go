//go:build !linux

package term

func nextProbeSHMName() string {
	return "/tb-unsupported"
}

type SHMBuffer struct{}

func NewSHMBuffer(_ string, _ int) (*SHMBuffer, error) {
	return nil, ErrSHMUnsupported
}

func (b *SHMBuffer) Name() string {
	return ""
}

func (b *SHMBuffer) Bytes() []byte {
	return nil
}

func (b *SHMBuffer) Close() error {
	return nil
}

type SHMPool struct{}

func NewSHMPool(_, _ int) (*SHMPool, error) {
	return nil, ErrSHMUnsupported
}

func (p *SHMPool) Prefix() string {
	return ""
}

func (p *SHMPool) WriteFrame(_ []byte) (string, error) {
	return "", ErrSHMUnsupported
}

func (p *SHMPool) Close() error {
	return nil
}
