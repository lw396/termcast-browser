package config_test

import (
	json "encoding/json/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lw396/termcast-browser/internal/config"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/term"
)

func TestResolvePathPrecedence(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	xdg := filepath.Join(t.TempDir(), "xdg")
	envPath := filepath.Join(t.TempDir(), "env-config.json")
	flagPath := filepath.Join(t.TempDir(), "flag-config.json")

	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("TERMCAST_CONFIG", "")

	if got, want := config.ResolvePath(""), filepath.Join(home, ".config", "termcast-browser", "config.json"); got != want {
		t.Fatalf("ResolvePath() home fallback = %q, want %q", got, want)
	}

	t.Setenv("XDG_CONFIG_HOME", xdg)
	if got, want := config.ResolvePath(""), filepath.Join(xdg, "termcast-browser", "config.json"); got != want {
		t.Fatalf("ResolvePath() XDG = %q, want %q", got, want)
	}

	t.Setenv("TERMCAST_CONFIG", envPath)
	if got := config.ResolvePath(""); got != envPath {
		t.Fatalf("ResolvePath() TERMCAST_CONFIG = %q, want %q", got, envPath)
	}

	if got := config.ResolvePath(flagPath); got != flagPath {
		t.Fatalf("ResolvePath(flag) = %q, want %q", got, flagPath)
	}
}

func TestLoadMissingFileReturnsDefaultsWithoutCreatingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "config.json")

	cfg, warnings := config.Load(path)
	if len(warnings) != 0 {
		t.Fatalf("Load(missing) warnings = %v, want none", warnings)
	}
	want := config.ViewerConfig{
		Version:      1,
		DPR:          "auto",
		Codec:        "auto",
		Quality:      "auto",
		QUIC:         true,
		GraphicsMode: "auto",
	}
	if cfg != want {
		t.Fatalf("Load(missing) = %+v, want %+v", cfg, want)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("Load(missing) created file or unexpected stat err = %v", err)
	}
}

func TestSaveLoadRoundTripAndAtomicPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested-cfg")
	path := filepath.Join(dir, "config.json")

	want := config.ViewerConfig{
		Version:      1,
		DPR:          "2",
		Codec:        "vp8",
		Quality:      "high",
		QUIC:         false,
		GraphicsMode: "file",
	}
	if err := config.Save(path, want); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("Stat(dir) error = %v", err)
	}
	if got := dirInfo.Mode().Perm(); got != 0o700 {
		t.Fatalf("parent dir mode = %04o, want 0700", got)
	}

	fileInfo, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat(file) error = %v", err)
	}
	if got := fileInfo.Mode().Perm(); got != 0o600 {
		t.Fatalf("config file mode = %04o, want 0600", got)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(dir) error = %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "config.json" {
		t.Fatalf("dir entries = %v, want only config.json (no leftover temp files)", entries)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if !strings.HasSuffix(string(raw), "\n") {
		t.Fatalf("saved JSON missing trailing newline: %q", string(raw))
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("saved JSON invalid: %v", err)
	}
	if parsed["version"] != float64(1) {
		t.Fatalf("saved JSON version = %v, want 1", parsed["version"])
	}

	got, warnings := config.Load(path)
	if len(warnings) != 0 {
		t.Fatalf("Load(saved) warnings = %v, want none", warnings)
	}
	if got != want {
		t.Fatalf("Load(saved) = %+v, want %+v", got, want)
	}
}

func TestLoadPartialJSONDefaultsOmittedQUICToTrue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"dpr":"1.5"}`), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	got, warnings := config.Load(path)
	if len(warnings) != 0 {
		t.Fatalf("Load(partial) warnings = %v, want none", warnings)
	}
	want := config.ViewerConfig{
		Version:      1,
		DPR:          "1.5",
		Codec:        "auto",
		Quality:      "auto",
		QUIC:         true,
		GraphicsMode: "auto",
	}
	if got != want {
		t.Fatalf("Load(partial) = %+v, want %+v", got, want)
	}
}

func TestResetWritesDefaultsAndSaveRejectsInvalidConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	bad := config.Defaults()
	bad.Codec = "invalid-codec"
	if err := config.Save(path, bad); err == nil {
		t.Fatal("Save(invalid codec) error = nil, want error")
	}

	custom := config.ViewerConfig{
		Version:      1,
		DPR:          "3",
		Codec:        "h264",
		Quality:      "low",
		QUIC:         false,
		GraphicsMode: "inline",
	}
	if err := config.Save(path, custom); err != nil {
		t.Fatalf("Save(custom) error = %v", err)
	}

	resetCfg, err := config.Reset(path)
	if err != nil {
		t.Fatalf("Reset() error = %v", err)
	}
	if resetCfg != config.Defaults() {
		t.Fatalf("Reset() = %+v, want defaults %+v", resetCfg, config.Defaults())
	}
	loaded, warnings := config.Load(path)
	if len(warnings) != 0 || loaded != config.Defaults() {
		t.Fatalf("Load(after Reset) = (%+v, %v), want defaults and no warnings", loaded, warnings)
	}
}

func TestLoadMalformedJSONAndInvalidFieldsWarnAndFallback(t *testing.T) {
	t.Run("malformed json preserves file and returns defaults", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.json")
		raw := "{not-valid-json"
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}

		got, warnings := config.Load(path)
		if got != config.Defaults() {
			t.Fatalf("Load(malformed) = %+v, want defaults", got)
		}
		if len(warnings) == 0 {
			t.Fatal("Load(malformed) warnings = empty, want non-fatal warning")
		}
		after, err := os.ReadFile(path)
		if err != nil || string(after) != raw {
			t.Fatalf("Load(malformed) modified file on disk: %q, err=%v", string(after), err)
		}
	})

	t.Run("unsupported version warns and falls back to defaults", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(path, []byte(`{"version":99,"dpr":"2"}`), 0o600); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}

		got, warnings := config.Load(path)
		if got != config.Defaults() {
			t.Fatalf("Load(v99) = %+v, want defaults", got)
		}
		if len(warnings) == 0 {
			t.Fatal("Load(v99) warnings = empty, want version warning")
		}
	})

	t.Run("invalid fields fall back to defaults while valid fields are preserved", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.json")
		body := `{"version":1,"dpr":"99","codec":"av1","quality":"high","quic":false,"graphics_mode":"sixel"}`
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}

		got, warnings := config.Load(path)
		want := config.ViewerConfig{
			Version:      1,
			DPR:          "auto",
			Codec:        "auto",
			Quality:      "high",
			QUIC:         false,
			GraphicsMode: "auto",
		}
		if got != want {
			t.Fatalf("Load(mixed) = %+v, want %+v", got, want)
		}
		if len(warnings) != 3 {
			t.Fatalf("Load(mixed) warnings = %v (len=%d), want 3 field warnings", warnings, len(warnings))
		}
	})
}

func TestMergeCLIAndEffectiveConversions(t *testing.T) {
	base := config.ViewerConfig{
		Version:      1,
		DPR:          "2",
		Codec:        "vp8",
		Quality:      "high",
		QUIC:         false,
		GraphicsMode: "file",
	}

	unchanged, err := base.MergeCLI(config.CLIOverrides{DPR: "auto", Codec: ""})
	if err != nil {
		t.Fatalf("MergeCLI(unset) error = %v", err)
	}
	if unchanged != base {
		t.Fatalf("MergeCLI(unset) = %+v, want unchanged %+v", unchanged, base)
	}

	overridden, err := base.MergeCLI(config.CLIOverrides{
		DPRSet:     true,
		DPR:        "1.5",
		CodecSet:   true,
		Codec:      "auto",
		QualitySet: true,
		Quality:    "auto",
	})
	if err != nil {
		t.Fatalf("MergeCLI(set) error = %v", err)
	}
	if overridden.DPR != "1.5" || overridden.Codec != "auto" || overridden.Quality != config.QualityAuto || overridden.QUIC != false || overridden.GraphicsMode != "file" {
		t.Fatalf("MergeCLI(set) = %+v, unexpected result", overridden)
	}

	dprVal, err := overridden.ParseDPR()
	if err != nil || dprVal != 1.5 {
		t.Fatalf("ParseDPR() = (%v, %v), want (1.5, nil)", dprVal, err)
	}
	if got := overridden.EffectiveCodec(); got != "" {
		t.Fatalf("EffectiveCodec(auto) = %q, want empty", got)
	}
	if got := base.EffectiveCodec(); got != media.CodecVP8 {
		t.Fatalf("EffectiveCodec(vp8) = %q, want vp8", got)
	}
	if got := base.EffectiveGraphicsMode(); got != term.GraphicsModeFile {
		t.Fatalf("EffectiveGraphicsMode(file) = %q, want file", got)
	}
	if got := config.Defaults().EffectiveGraphicsMode(); got != "" {
		t.Fatalf("EffectiveGraphicsMode(auto) = %q, want empty", got)
	}

	if _, err := base.MergeCLI(config.CLIOverrides{DPRSet: true, DPR: "0"}); err == nil {
		t.Fatal("MergeCLI(invalid dpr) error = nil, want error")
	}
	if _, err := base.MergeCLI(config.CLIOverrides{CodecSet: true, Codec: "invalid"}); err == nil || !strings.Contains(err.Error(), "unsupported codec") {
		t.Fatalf("MergeCLI(invalid codec) error = %v, want unsupported codec", err)
	}
	if _, err := base.MergeCLI(config.CLIOverrides{QualitySet: true, Quality: "ultra"}); err == nil || !strings.Contains(err.Error(), "unsupported quality") {
		t.Fatalf("MergeCLI(invalid quality) error = %v, want unsupported quality", err)
	}
}

func TestConfigPreservesLegacyBalancedAndSupportsAutoRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"dpr":"auto","codec":"auto","quality":"balanced","quic":true,"graphics_mode":"auto"}`), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	legacy, warnings := config.Load(path)
	if len(warnings) != 0 || legacy.Quality != config.QualityBalanced {
		t.Fatalf("Load(legacy balanced) = (%+v, %v), want balanced with no warnings", legacy, warnings)
	}

	autoCfg := config.Defaults()
	autoCfg.Quality = config.QualityAuto
	if err := config.Save(path, autoCfg); err != nil {
		t.Fatalf("Save(auto) error = %v", err)
	}
	got, warnings := config.Load(path)
	if len(warnings) != 0 || got.Quality != config.QualityAuto {
		t.Fatalf("Load(auto) = (%+v, %v), want auto with no warnings", got, warnings)
	}
}
