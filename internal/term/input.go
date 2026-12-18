package term

import "github.com/lw396/termcast-browser/internal/protocol"

type InputParser struct{}

func NewInputParser() *InputParser {
	return &InputParser{}
}

func (p *InputParser) Feed(_ []byte) ([]protocol.ControlMessage, error) {
	return nil, ErrNotImplemented
}
