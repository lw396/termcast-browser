package config

import (
	"cmp"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/paths"
	"github.com/lw396/termcast-browser/internal/term"
)

const (
	CurrentVersion = 1
	EnvConfigPath  = "TERMCAST_CONFIG"

	Auto = "auto"

	QualityAuto     = string(media.QualityAuto)
	QualityLow      = string(media.QualityLow)
	QualityBalanced = string(media.QualityBalanced)
	QualityHigh     = string(media.QualityHigh)

	GraphicsModeAuto   = "auto"
	GraphicsModeSHM    = "shm"
	GraphicsModeFile   = "file"
	GraphicsModeInline = "inline"
)

type ViewerConfig struct {
	Version      int    `json:"version"`
	DPR          string `json:"dpr"`
	Codec        string `json:"codec"`
	Quality      string `json:"quality"`
	QUIC         bool   `json:"quic"`
	GraphicsMode string `json:"graphics_mode"`
}

type CLIOverrides struct {
	DPRSet     bool
	DPR        string
	CodecSet   bool
	Codec      string
	QualitySet bool
	Quality    string
}

func Defaults() ViewerConfig {
	return ViewerConfig{
		Version:      CurrentVersion,
		DPR:          Auto,
		Codec:        Auto,
		Quality:      QualityAuto,
		QUIC:         true,
		GraphicsMode: GraphicsModeAuto,
	}
}

func ResolvePath(explicit string) string {
	return cmp.Or(
		strings.TrimSpace(explicit),
		strings.TrimSpace(os.Getenv(EnvConfigPath)),
		paths.ConfigFilePath(),
	)
}

func Load(path string) (ViewerConfig, []string) {
	def := Defaults()
	if strings.TrimSpace(path) == "" {
		return def, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return def, nil
		}
		return def, []string{fmt.Sprintf("read failed: %v", err)}
	}

	cfg := Defaults()
	if err := json.Unmarshal(data, &cfg); err != nil {
		return def, []string{fmt.Sprintf("invalid JSON: %v", err)}
	}
	return cfg.Normalize()
}

func Save(path string, cfg ViewerConfig) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("config: save path is empty")
	}
	normalized, err := normalizeForSave(cfg)
	if err != nil {
		return err
	}
	data, err := json.Marshal(normalized, jsontext.WithIndent("  "))
	if err != nil {
		return fmt.Errorf("config: marshal: %w", err)
	}
	data = append(data, '\n')
	return writeFileAtomic(path, data)
}

func Reset(path string) (ViewerConfig, error) {
	def := Defaults()
	if err := Save(path, def); err != nil {
		return ViewerConfig{}, err
	}
	return def, nil
}

func (c ViewerConfig) Normalize() (ViewerConfig, []string) {
	def := Defaults()
	if c.Version != CurrentVersion {
		return def, []string{fmt.Sprintf("unsupported config version %d (expected %d); using defaults", c.Version, CurrentVersion)}
	}

	var warnings []string
	out := c

	dpr, err := normalizeDPR(out.DPR)
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("invalid dpr %q; using default %q", out.DPR, def.DPR))
		dpr = def.DPR
	}
	out.DPR = dpr

	codec, err := normalizeCodec(out.Codec)
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("invalid codec %q; using default %q", out.Codec, def.Codec))
		codec = def.Codec
	}
	out.Codec = codec

	quality, err := normalizeQuality(out.Quality)
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("invalid quality %q; using default %q", out.Quality, def.Quality))
		quality = def.Quality
	}
	out.Quality = quality

	gfx, err := normalizeGraphicsMode(out.GraphicsMode)
	if err != nil {
		warnings = append(warnings, fmt.Sprintf("invalid graphics_mode %q; using default %q", out.GraphicsMode, def.GraphicsMode))
		gfx = def.GraphicsMode
	}
	out.GraphicsMode = gfx

	return out, warnings
}

func (c ViewerConfig) MergeCLI(overrides CLIOverrides) (ViewerConfig, error) {
	out := c
	if overrides.DPRSet {
		dpr, err := normalizeDPR(overrides.DPR)
		if err != nil {
			return ViewerConfig{}, err
		}
		out.DPR = dpr
	}
	if overrides.CodecSet {
		codec, err := normalizeCodec(overrides.Codec)
		if err != nil {
			return ViewerConfig{}, err
		}
		out.Codec = codec
	}
	if overrides.QualitySet {
		quality, err := normalizeQuality(overrides.Quality)
		if err != nil {
			return ViewerConfig{}, err
		}
		out.Quality = quality
	}
	return out, nil
}

func (c ViewerConfig) ParseDPR() (float64, error) {
	return term.ParseDPR(c.DPR)
}

func (c ViewerConfig) EffectiveCodec() media.Codec {
	codec, err := normalizeCodec(c.Codec)
	if err != nil || codec == Auto {
		return ""
	}
	return media.Codec(codec)
}

func (c ViewerConfig) EffectiveGraphicsMode() term.GraphicsMode {
	mode, err := normalizeGraphicsMode(c.GraphicsMode)
	if err != nil || mode == GraphicsModeAuto {
		return ""
	}
	return term.GraphicsMode(mode)
}

func normalizeForSave(cfg ViewerConfig) (ViewerConfig, error) {
	if cfg.Version == 0 {
		cfg.Version = CurrentVersion
	}
	if cfg.Version != CurrentVersion {
		return ViewerConfig{}, fmt.Errorf("config: unsupported version %d", cfg.Version)
	}
	dpr, err := normalizeDPR(cfg.DPR)
	if err != nil {
		return ViewerConfig{}, err
	}
	codec, err := normalizeCodec(cfg.Codec)
	if err != nil {
		return ViewerConfig{}, err
	}
	quality, err := normalizeQuality(cfg.Quality)
	if err != nil {
		return ViewerConfig{}, err
	}
	gfx, err := normalizeGraphicsMode(cfg.GraphicsMode)
	if err != nil {
		return ViewerConfig{}, err
	}
	cfg.DPR = dpr
	cfg.Codec = codec
	cfg.Quality = quality
	cfg.GraphicsMode = gfx
	return cfg, nil
}

func normalizeDPR(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, Auto) {
		return Auto, nil
	}
	if _, err := term.ParseDPR(trimmed); err != nil {
		return "", err
	}
	return trimmed, nil
}

func normalizeCodec(raw string) (string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" || trimmed == Auto {
		return Auto, nil
	}
	if err := media.ValidateCodec(media.Codec(trimmed)); err != nil {
		return "", err
	}
	return trimmed, nil
}

func normalizeQuality(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return QualityAuto, nil
	}
	preset, err := media.ParseQualityPreset(raw)
	if err != nil {
		return "", fmt.Errorf("config: unsupported quality %q", raw)
	}
	return string(preset), nil
}

func normalizeGraphicsMode(raw string) (string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	switch trimmed {
	case "", GraphicsModeAuto:
		return GraphicsModeAuto, nil
	case GraphicsModeSHM, GraphicsModeFile, GraphicsModeInline:
		return trimmed, nil
	default:
		return "", fmt.Errorf("config: unsupported graphics_mode %q", raw)
	}
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("config: create directory %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		return fmt.Errorf("config: create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}

	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return fmt.Errorf("config: chmod temp file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("config: write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("config: sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("config: close temp file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("config: rename temp file: %w", err)
	}
	return nil
}
