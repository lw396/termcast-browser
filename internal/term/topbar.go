package term

import (
	"io"

	"github.com/lw396/termcast-browser/internal/protocol"
)

type FocusMode uint8

const (
	FocusCanvas FocusMode = iota
	FocusAddressBar
)

type TopBar struct {
	out   io.Writer
	focus FocusMode
	state protocol.WorkspaceState
}

func NewTopBar(out io.Writer) *TopBar {
	return &TopBar{out: out}
}

func (b *TopBar) SetState(state protocol.WorkspaceState) {
	b.state = state
}

func (b *TopBar) SetFocus(mode FocusMode) {
	b.focus = mode
}

func (b *TopBar) Render(_ int) error {
	return ErrNotImplemented
}
