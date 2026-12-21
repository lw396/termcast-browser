package plugin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
)

const defaultTermcastBin = "termcast-browser"

var (
	ErrDuplicateAdapter = errors.New("plugin: adapter already registered")
	ErrUnknownAdapter   = errors.New("plugin: unknown adapter")
	ErrOpenNotSupported = errors.New("plugin: adapter does not implement runtime open")
)

type DetectResult struct {
	Detected   bool
	BinaryPath string
	ConfigPath string
}

type InstallOptions struct {
	DryRun     bool
	Key        string
	Mode       string
	BinaryPath string
}

type InstallResult struct {
	Name       string
	ConfigPath string
	ScriptPath string
	BackupPath string
	Changed    bool
	DryRun     bool
	Preview    string
}

type UninstallOptions struct {
	DryRun bool
}

type UninstallResult struct {
	Name       string
	ConfigPath string
	ScriptPath string
	BackupPath string
	Removed    bool
	DryRun     bool
	Preview    string
}

type StatusResult struct {
	Name       string
	Detected   bool
	Installed  bool
	BinaryPath string
	ConfigPath string
	ScriptPath string
	Mode       string
}

type OpenOptions struct {
	Mode     string
	Host     string
	PaneID   string
	Ratio    float64
	Bin      string
	HerdrBin string
	DryRun   bool
	Stdin    io.Reader
	Stdout   io.Writer
	Stderr   io.Writer
}

type OpenResult struct {
	Adapter  string
	Mode     string
	Target   string
	PaneID   string
	Commands [][]string
}

type Adapter interface {
	Name() string
	Detect(ctx context.Context) DetectResult
	Install(ctx context.Context, opts InstallOptions) (InstallResult, error)
	Uninstall(ctx context.Context, opts UninstallOptions) (UninstallResult, error)
	Status(ctx context.Context) StatusResult
}

type Opener interface {
	Open(ctx context.Context, opts OpenOptions) (OpenResult, error)
}

type Registry struct {
	order    []string
	adapters map[string]Adapter
}

func NewRegistry(adapters ...Adapter) *Registry {
	r := &Registry{
		adapters: make(map[string]Adapter, len(adapters)),
	}
	for _, a := range adapters {
		_ = r.Register(a)
	}
	return r
}

func DefaultRegistry() *Registry {
	return NewRegistry(
		NewRexAdapter(),
		NewHerdrAdapter(),
	)
}

func (r *Registry) Register(adapter Adapter) error {
	if adapter == nil {
		return errors.New("plugin: nil adapter")
	}
	name := strings.ToLower(strings.TrimSpace(adapter.Name()))
	if name == "" {
		return errors.New("plugin: empty adapter name")
	}
	if _, exists := r.adapters[name]; exists {
		return fmt.Errorf("%w: %s", ErrDuplicateAdapter, name)
	}
	r.order = append(r.order, name)
	r.adapters[name] = adapter
	return nil
}

func (r *Registry) Get(name string) (Adapter, bool) {
	a, ok := r.adapters[strings.ToLower(strings.TrimSpace(name))]
	return a, ok
}

func (r *Registry) Names() []string {
	return slices.Clone(r.order)
}

func (r *Registry) All() []Adapter {
	out := make([]Adapter, 0, len(r.order))
	for _, name := range r.order {
		out = append(out, r.adapters[name])
	}
	return out
}

func (r *Registry) Detected(ctx context.Context) []Adapter {
	var out []Adapter
	for _, a := range r.All() {
		if a.Detect(ctx).Detected {
			out = append(out, a)
		}
	}
	return out
}

func (r *Registry) Resolve(ctx context.Context, spec string) ([]Adapter, error) {
	trimmed := strings.ToLower(strings.TrimSpace(spec))
	if trimmed == "" || trimmed == "all" {
		return r.Detected(ctx), nil
	}
	var out []Adapter
	for part := range strings.SplitSeq(trimmed, ",") {
		name := strings.TrimSpace(part)
		if name == "" {
			continue
		}
		if name == "all" {
			return r.Detected(ctx), nil
		}
		adapter, ok := r.Get(name)
		if !ok {
			return nil, fmt.Errorf("%w: %s (supported: %s)", ErrUnknownAdapter, name, strings.Join(r.Names(), ", "))
		}
		if !slices.Contains(out, adapter) {
			out = append(out, adapter)
		}
	}
	return out, nil
}

func (r *Registry) ResolveForUninstall(ctx context.Context, spec string) ([]Adapter, error) {
	trimmed := strings.ToLower(strings.TrimSpace(spec))
	if trimmed == "" || trimmed == "all" {
		return r.All(), nil
	}
	return r.Resolve(ctx, trimmed)
}

func (r *Registry) Open(ctx context.Context, name string, opts OpenOptions) (OpenResult, error) {
	adapter, ok := r.Get(name)
	if !ok {
		return OpenResult{}, fmt.Errorf("%w: %s (supported: %s)", ErrUnknownAdapter, name, strings.Join(r.Names(), ", "))
	}
	opener, ok := adapter.(Opener)
	if !ok {
		return OpenResult{}, fmt.Errorf("%w: %s", ErrOpenNotSupported, adapter.Name())
	}
	return opener.Open(ctx, opts)
}
