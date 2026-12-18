//go:build unix

package term

type SHMBuffer struct {
	name string
	data []byte
}

func NewSHMBuffer(name string, size int) (*SHMBuffer, error) {
	_ = name
	_ = size
	return nil, ErrNotImplemented
}

func (b *SHMBuffer) Name() string {
	return b.name
}

func (b *SHMBuffer) Bytes() []byte {
	return b.data
}

func (b *SHMBuffer) Close() error {
	return nil
}
