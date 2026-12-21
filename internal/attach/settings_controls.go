package attach

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"

	"github.com/lw396/termcast-browser/internal/config"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/term"
)

const (
	settingsItemZoom     = "zoom"
	settingsItemDPR      = "dpr"
	settingsItemQuality  = "quality"
	settingsItemGraphics = "graphics_mode"
)

var (
	dprChoices     = []string{config.Auto, "1", "1.5", "2", "3"}
	qualityChoices = []string{
		config.QualityLow,
		config.QualityBalanced,
		config.QualityHigh,
	}
	graphicsModeChoices = []string{
		config.GraphicsModeAuto,
		config.GraphicsModeSHM,
		config.GraphicsModeFile,
		config.GraphicsModeInline,
	}
)

func (v *viewerRuntime) applySettingsAction(ctx context.Context, act term.SettingsAction) {
	switch act.Kind {
	case term.SettingsActionClose:
		v.closeSettingsModal(ctx)
		return
	case term.SettingsActionSelect:
		v.refreshSettingsModal()
		return
	case term.SettingsActionNone:
		return
	}

	switch act.ItemID {
	case settingsItemZoom:
		v.handleZoomSettingsAction(ctx, act.Kind)
	case settingsItemDPR:
		v.handleDPRSettingsAction(ctx, act.Kind)
	case settingsItemQuality:
		v.handleQualitySettingsAction(ctx, act.Kind)
	case settingsItemGraphics:
		v.handleGraphicsModeSettingsAction(act.Kind)
	case settingsItemCodec:
		v.handleCodecSettingsAction(act.Kind)
	case settingsItemQUIC:
		v.handleQUICSettingsAction(act.Kind)
	case settingsItemReset:
		v.handleResetSettingsAction(ctx)
	}
}

func (v *viewerRuntime) handleZoomSettingsAction(ctx context.Context, kind term.SettingsActionKind) {
	ws := v.workspaceSnapshot()
	if focused, ok := ws.FocusedPage(); ok && focused.Kind != protocol.WorkspaceUser {
		return
	}
	switch kind {
	case term.SettingsActionPrev:
		_ = v.sendZoom(ctx, ws, protocol.ZoomOut)
	case term.SettingsActionNext:
		_ = v.sendZoom(ctx, ws, protocol.ZoomIn)
	case term.SettingsActionReset, term.SettingsActionActivate:
		_ = v.sendZoom(ctx, ws, protocol.ZoomReset)
	}
}

func (v *viewerRuntime) handleDPRSettingsAction(ctx context.Context, kind term.SettingsActionKind) {
	v.stateMu.Lock()
	nextStr := nextDPRChoice(v.prefs.DPR, kind)
	nextVal, err := term.ParseDPR(nextStr)
	if err != nil {
		v.stateMu.Unlock()
		return
	}
	v.prefs.DPR = nextStr
	v.dprOverride = nextVal
	ws := v.winSize
	prefs := v.prefs
	configPath := v.configPath
	v.stateMu.Unlock()

	physW, physH := ws.CanvasPhysicalSize(term.TopBarRows)
	vp := ws.CanvasViewportWithDPR(term.TopBarRows, nextVal)
	if v.onDPRChanged != nil {
		v.onDPRChanged(nextVal, vp)
	}
	v.persistPreferences(configPath, prefs)
	if vp.Width > 0 && vp.Height > 0 {
		v.handleCanvasResize(physW, physH, vp)
		_ = v.sess.SendControl(ctx, protocol.ControlMessage{
			Type:   protocol.MessageTypeResize,
			Resize: &vp,
		})
		return
	}
	v.refreshSettingsModal()
}

func (v *viewerRuntime) handleQualitySettingsAction(ctx context.Context, kind term.SettingsActionKind) {
	v.stateMu.Lock()
	nextQuality := nextQualityChoice(v.prefs.Quality, kind)
	v.prefs.Quality = nextQuality
	prefs := v.prefs
	configPath := v.configPath
	codec := cmp.Or(v.daemonStatus.Codec, v.negotiatedCodec)
	v.stateMu.Unlock()

	if v.onQualityChanged != nil {
		v.onQualityChanged(nextQuality)
	}
	v.persistPreferences(configPath, prefs)
	if codec != string(media.CodecRaw) {
		_ = v.sess.SendControl(ctx, protocol.ControlMessage{
			Type:           protocol.MessageTypeStreamSettings,
			StreamSettings: &protocol.StreamSettings{Quality: nextQuality},
		})
	}
	v.refreshSettingsModal()
}

func (v *viewerRuntime) handleGraphicsModeSettingsAction(kind term.SettingsActionKind) {
	v.stateMu.Lock()
	nextMode := nextGraphicsModeChoice(v.prefs.GraphicsMode, kind)
	v.prefs.GraphicsMode = nextMode
	probed := cmp.Or(v.probedGraphicsMode, term.GraphicsModeInline)
	prefs := v.prefs
	configPath := v.configPath
	v.stateMu.Unlock()

	target := term.GraphicsMode(nextMode)
	if nextMode == config.GraphicsModeAuto {
		target = probed
	}
	v.renderer.SetMode(target)
	v.persistPreferences(configPath, prefs)
	v.refreshSettingsModal()
}

func (v *viewerRuntime) persistPreferences(configPath string, prefs config.ViewerConfig) {
	if configPath == "" {
		return
	}
	if err := config.Save(configPath, prefs); err != nil {
		v.setSettingsFeedback(fmt.Sprintf("Save failed: %v", err), true)
		return
	}
	v.setSettingsFeedback("Saved", false)
}

func (v *viewerRuntime) settingsItemsLocked() []term.SettingsItem {
	dpr := v.viewport.DeviceScaleFactor
	if dpr <= 0 {
		dpr = term.ResolveDPR(v.winSize, v.dprOverride)
	}
	codec := cmp.Or(v.daemonStatus.Codec, v.negotiatedCodec)
	return []term.SettingsItem{
		zoomSettingsItem(v.focusedPage),
		dprSettingsItem(v.prefs, dpr),
		qualitySettingsItem(v.prefs, codec),
		graphicsModeSettingsItem(v.prefs, v.renderer.Mode()),
		codecSettingsItem(v.prefs, v.isLocalSession()),
		quicSettingsItem(v.prefs, v.isLocalSession()),
		resetSettingsItem(),
	}
}

func zoomSettingsItem(page protocol.PageSummary) term.SettingsItem {
	if page.Kind == protocol.WorkspaceAgent {
		return term.SettingsItem{
			ID:       settingsItemZoom,
			Label:    "Page Zoom",
			Value:    "—",
			Note:     "User Space only",
			Kind:     term.SettingsItemStepper,
			Disabled: true,
		}
	}
	pct := int(math.Round(cmp.Or(page.Zoom, 1.0) * 100))
	note := ""
	if pct != 100 {
		note = "0: reset"
	}
	return term.SettingsItem{
		ID:    settingsItemZoom,
		Label: "Page Zoom",
		Value: fmt.Sprintf("%d%%", pct),
		Note:  note,
		Kind:  term.SettingsItemStepper,
	}
}

func dprSettingsItem(prefs config.ViewerConfig, effectiveDPR float64) term.SettingsItem {
	val := cmp.Or(prefs.DPR, config.Auto)
	note := ""
	if val == config.Auto && effectiveDPR > 0 {
		note = strconv.FormatFloat(effectiveDPR, 'f', -1, 64) + "x"
	}
	return term.SettingsItem{
		ID:    settingsItemDPR,
		Label: "DPR",
		Value: val,
		Note:  note,
		Kind:  term.SettingsItemStepper,
	}
}

func qualitySettingsItem(prefs config.ViewerConfig, activeCodec string) term.SettingsItem {
	val := cmp.Or(prefs.Quality, config.QualityBalanced)
	note := ""
	if activeCodec == string(media.CodecRaw) {
		note = "raw: uncompressed"
	}
	return term.SettingsItem{
		ID:    settingsItemQuality,
		Label: "Video Quality",
		Value: val,
		Note:  note,
		Kind:  term.SettingsItemStepper,
	}
}

func graphicsModeSettingsItem(prefs config.ViewerConfig, activeMode term.GraphicsMode) term.SettingsItem {
	val := cmp.Or(prefs.GraphicsMode, config.GraphicsModeAuto)
	note := ""
	if val == config.GraphicsModeAuto && activeMode != "" {
		note = string(activeMode)
	}
	return term.SettingsItem{
		ID:    settingsItemGraphics,
		Label: "Kitty Graphics",
		Value: val,
		Note:  note,
		Kind:  term.SettingsItemStepper,
	}
}

func nextDPRChoice(current string, kind term.SettingsActionKind) string {
	switch kind {
	case term.SettingsActionReset:
		return config.Auto
	case term.SettingsActionPrev:
		return stepDPR(current, -1)
	case term.SettingsActionNext, term.SettingsActionActivate:
		return stepDPR(current, 1)
	default:
		return cmp.Or(current, config.Auto)
	}
}

func stepDPR(current string, delta int) string {
	curVal, err := term.ParseDPR(current)
	if err != nil {
		curVal = 0
	}
	for i, opt := range dprChoices {
		optVal, _ := term.ParseDPR(opt)
		if math.Abs(optVal-curVal) < 1e-6 {
			return dprChoices[(i+delta+len(dprChoices))%len(dprChoices)]
		}
	}
	if delta > 0 {
		for _, opt := range dprChoices[1:] {
			if optVal, _ := term.ParseDPR(opt); optVal > curVal {
				return opt
			}
		}
		return config.Auto
	}
	for i := len(dprChoices) - 1; i >= 1; i-- {
		if optVal, _ := term.ParseDPR(dprChoices[i]); optVal < curVal {
			return dprChoices[i]
		}
	}
	return config.Auto
}

func nextQualityChoice(current string, kind term.SettingsActionKind) string {
	switch kind {
	case term.SettingsActionReset:
		return config.QualityBalanced
	case term.SettingsActionPrev:
		return stepOption(qualityChoices, current, -1)
	case term.SettingsActionNext, term.SettingsActionActivate:
		return stepOption(qualityChoices, current, 1)
	default:
		return cmp.Or(current, config.QualityBalanced)
	}
}

func nextGraphicsModeChoice(current string, kind term.SettingsActionKind) string {
	switch kind {
	case term.SettingsActionReset:
		return config.GraphicsModeAuto
	case term.SettingsActionPrev:
		return stepOption(graphicsModeChoices, current, -1)
	case term.SettingsActionNext, term.SettingsActionActivate:
		return stepOption(graphicsModeChoices, current, 1)
	default:
		return cmp.Or(current, config.GraphicsModeAuto)
	}
}

func stepOption(options []string, current string, delta int) string {
	idx := slices.Index(options, current)
	if idx < 0 {
		idx = 0
	}
	return options[(idx+delta+len(options))%len(options)]
}

func (c *Client) initialPreferences() config.ViewerConfig {
	c.mu.Lock()
	cfg := c.cfg
	c.mu.Unlock()

	if cfg.Preferences.Version != 0 {
		norm, _ := cfg.Preferences.Normalize()
		return norm
	}
	prefs := config.Defaults()
	if cfg.DPR > 0 {
		prefs.DPR = strconv.FormatFloat(cfg.DPR, 'f', -1, 64)
	}
	if cfg.Codec != "" {
		prefs.Codec = string(cfg.Codec)
	}
	if cfg.Quality != "" {
		prefs.Quality = cfg.Quality
	}
	if cfg.DisableQUIC {
		prefs.QUIC = false
	}
	if cfg.GraphicsMode != "" {
		prefs.GraphicsMode = string(cfg.GraphicsMode)
	}
	norm, _ := prefs.Normalize()
	return norm
}

func (c *Client) updateDPR(dpr float64, vp protocol.Viewport) {
	c.mu.Lock()
	c.cfg.DPR = dpr
	if vp.Width > 0 && vp.Height > 0 {
		c.cfg.Viewport = vp
	}
	c.mu.Unlock()
}

type clientMutableSettings struct {
	codec       media.Codec
	disableQUIC bool
	quality     string
}

func (c *Client) mutableSettings() clientMutableSettings {
	c.mu.Lock()
	defer c.mu.Unlock()
	return clientMutableSettings{
		codec:       c.cfg.Codec,
		disableQUIC: c.cfg.DisableQUIC,
		quality:     cmp.Or(c.cfg.Quality, c.cfg.Preferences.Quality),
	}
}

func (c *Client) updateQuality(quality string) {
	c.mu.Lock()
	c.cfg.Quality = quality
	c.mu.Unlock()
}
