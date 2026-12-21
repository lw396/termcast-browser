package plugin_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lw396/termcast-browser/internal/plugin"
)

type stubAdapter struct {
	name     string
	detected bool
	status   plugin.StatusResult
}

func (s *stubAdapter) Name() string { return s.name }
func (s *stubAdapter) Detect(context.Context) plugin.DetectResult {
	return plugin.DetectResult{Detected: s.detected, BinaryPath: "/usr/bin/" + s.name}
}
func (s *stubAdapter) Install(context.Context, plugin.InstallOptions) (plugin.InstallResult, error) {
	return plugin.InstallResult{Name: s.name, Changed: true}, nil
}
func (s *stubAdapter) Uninstall(context.Context, plugin.UninstallOptions) (plugin.UninstallResult, error) {
	return plugin.UninstallResult{Name: s.name, Removed: true}, nil
}
func (s *stubAdapter) Status(context.Context) plugin.StatusResult { return s.status }

type stubOpenerAdapter struct {
	stubAdapter
	openRes plugin.OpenResult
}

func (s *stubOpenerAdapter) Open(context.Context, plugin.OpenOptions) (plugin.OpenResult, error) {
	return s.openRes, nil
}

func TestRegistryRegistrationDetectionAndOpen(t *testing.T) {
	alpha := &stubAdapter{name: "alpha", detected: true}
	beta := &stubOpenerAdapter{
		stubAdapter: stubAdapter{name: "beta", detected: false},
		openRes:     plugin.OpenResult{Adapter: "beta", Mode: "split", Target: "local"},
	}

	reg := plugin.NewRegistry(alpha, beta)
	if err := reg.Register(alpha); !errors.Is(err, plugin.ErrDuplicateAdapter) {
		t.Fatalf("duplicate Register() error = %v, want ErrDuplicateAdapter", err)
	}

	if got := reg.Names(); len(got) != 2 || got[0] != "alpha" || got[1] != "beta" {
		t.Fatalf("Names() = %v, want [alpha beta]", got)
	}

	detected := reg.Detected(t.Context())
	if len(detected) != 1 || detected[0].Name() != "alpha" {
		t.Fatalf("Detected() = %v, want [alpha]", detected)
	}

	if _, err := reg.Open(t.Context(), "alpha", plugin.OpenOptions{}); !errors.Is(err, plugin.ErrOpenNotSupported) {
		t.Fatalf("Open(non-opener) error = %v, want ErrOpenNotSupported", err)
	}
	if _, err := reg.Open(t.Context(), "unknown", plugin.OpenOptions{}); !errors.Is(err, plugin.ErrUnknownAdapter) {
		t.Fatalf("Open(unknown) error = %v, want ErrUnknownAdapter", err)
	}

	res, err := reg.Open(t.Context(), "beta", plugin.OpenOptions{})
	if err != nil || res.Target != "local" {
		t.Fatalf("Open(beta) = (%+v, %v), want local result", res, err)
	}

	allForUninstall, err := reg.ResolveForUninstall(t.Context(), "all")
	if err != nil || len(allForUninstall) != 2 {
		t.Fatalf("ResolveForUninstall(all) = (%v, %v), want 2 adapters", allForUninstall, err)
	}
}
