package plugin_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lw396/termcast-browser/internal/plugin"
	"github.com/lw396/termcast-browser/internal/setup"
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
}

func TestRegistryDoctorCheckFuncs(t *testing.T) {
	reg := plugin.NewRegistry(
		&stubAdapter{
			name: "rex",
			status: plugin.StatusResult{
				Name:       "rex",
				Detected:   true,
				Installed:  true,
				BinaryPath: "/usr/bin/rex",
				ConfigPath: "/home/u/.config/rex/init.lua",
			},
		},
		&stubAdapter{
			name: "herdr",
			status: plugin.StatusResult{
				Name:       "herdr",
				Detected:   true,
				Installed:  false,
				BinaryPath: "/usr/local/bin/herdr",
				ConfigPath: "/home/u/.config/herdr/config.toml",
			},
		},
		&stubAdapter{
			name: "tmux",
			status: plugin.StatusResult{
				Name:      "tmux",
				Detected:  false,
				Installed: false,
			},
		},
	)

	fns := reg.DoctorCheckFuncs()
	if len(fns) != 3 {
		t.Fatalf("len(DoctorCheckFuncs) = %d, want 3", len(fns))
	}

	c0 := fns[0](t.Context())
	if c0.Status != setup.StatusOK || !strings.Contains(c0.Name, "rex") || !strings.Contains(c0.Summary, "installed") {
		t.Fatalf("rex check = %+v", c0)
	}
	c1 := fns[1](t.Context())
	if c1.Status != setup.StatusInfo || !strings.Contains(c1.Hint, "setup --plugin herdr") {
		t.Fatalf("herdr check = %+v", c1)
	}
	c2 := fns[2](t.Context())
	if c2.Status != setup.StatusInfo || !strings.Contains(c2.Summary, "not detected") {
		t.Fatalf("tmux check = %+v", c2)
	}
}
