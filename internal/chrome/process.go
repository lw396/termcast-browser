package chrome

import (
	"context"
	"errors"
)

var ErrNotImplemented = errors.New("chrome: not implemented")

type ProcessConfig struct {
	Binary        string
	CDPAddr       string
	UserDataDir   string
	InitialWidth  int
	InitialHeight int
	ExtraArgs     []string
}

type Process struct {
	cfg ProcessConfig
}

func NewProcess(cfg ProcessConfig) *Process {
	return &Process{cfg: cfg}
}

func (p *Process) Start(_ context.Context) error {
	return ErrNotImplemented
}

func (p *Process) CDPAddr() string {
	return p.cfg.CDPAddr
}

func (p *Process) Close() error {
	return nil
}
