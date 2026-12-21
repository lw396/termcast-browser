package attach

import (
	"cmp"
	"context"
	"fmt"
	"math"

	"github.com/lw396/termcast-browser/internal/config"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/term"
)

const (
	settingsItemCodec = "codec"
	settingsItemQUIC  = "quic"
	settingsItemReset = "reset"
)

var codecChoiceSpec = optionChoiceSpec{
	options: []string{
		config.Auto,
		string(media.CodecRaw),
		string(media.CodecH264),
		string(media.CodecVP8),
	},
	defaultVal: config.Auto,
}

func (v *viewerRuntime) isLocalSession() bool {
	return v.settings.baseTransport == transportModeLocal
}

func (v *viewerRuntime) handleCodecSettingsAction(kind term.SettingsActionKind) {
	v.stateMu.Lock()
	nextCodec := nextOptionChoice(codecChoiceSpec, v.settings.prefs.Codec, kind)
	v.settings.prefs.Codec = nextCodec
	v.settings.savedPrefs.Codec = nextCodec
	runtimePrefs := v.settings.prefs
	savedPrefs := v.settings.savedPrefs
	configPath := v.settings.configPath
	curCodec := cmp.Or(v.settings.daemonStatus.Codec, v.settings.negotiatedCodec)
	v.stateMu.Unlock()

	if v.settings.hooks.onCodecChanged != nil {
		v.settings.hooks.onCodecChanged(runtimePrefs.EffectiveCodec())
	}
	v.persistPreferences(configPath, savedPrefs)

	target := resolveEffectiveCodec(nextCodec, v.isLocalSession())
	if v.reconnect != nil && curCodec != "" && string(target) != curCodec {
		v.triggerSettingsReconnect()
		return
	}
	v.refreshSettingsModal()
}

func (v *viewerRuntime) handleQUICSettingsAction(kind term.SettingsActionKind) {
	v.stateMu.Lock()
	nextQUIC := !v.settings.prefs.QUIC
	if kind == term.SettingsActionReset {
		nextQUIC = true
	}
	if nextQUIC == v.settings.prefs.QUIC {
		v.stateMu.Unlock()
		v.refreshSettingsModal()
		return
	}
	v.settings.prefs.QUIC = nextQUIC
	v.settings.savedPrefs.QUIC = nextQUIC
	savedPrefs := v.settings.savedPrefs
	configPath := v.settings.configPath
	v.stateMu.Unlock()

	if v.settings.hooks.onQUICChanged != nil {
		v.settings.hooks.onQUICChanged(!nextQUIC)
	}
	v.persistPreferences(configPath, savedPrefs)

	if v.reconnect != nil && !v.isLocalSession() {
		v.triggerSettingsReconnect()
		return
	}
	v.refreshSettingsModal()
}

type resetSnapshot struct {
	def         config.ViewerConfig
	ws          term.WinSize
	prevVP      protocol.Viewport
	prevDPR     float64
	prevQuality string
	prevQUIC    bool
	curCodec    string
	probedGfx   term.GraphicsMode
}

func (v *viewerRuntime) handleResetSettingsAction(ctx context.Context) {
	snap, configPath := v.resetPreferencesState()
	v.persistResetDefaults(configPath)

	physW, physH := snap.ws.CanvasPhysicalSize(term.TopBarRows)
	vp := snap.ws.CanvasViewportWithDPR(term.TopBarRows, 0)
	v.syncResetClientConfig(snap.def, vp)
	v.renderer.SetMode(snap.probedGfx)

	dprChanged := math.Abs(snap.prevDPR) > 1e-6 || (vp.Width > 0 && vp.Height > 0 && vp != snap.prevVP)
	if vp.Width > 0 && vp.Height > 0 && dprChanged {
		v.handleCanvasResize(physW, physH, vp)
	}

	if v.shouldReconnectAfterReset(snap) {
		v.triggerSettingsReconnect()
		return
	}

	v.sendResetHotControls(ctx, snap, vp, dprChanged)
	v.refreshSettingsModal()
}

func (v *viewerRuntime) resetPreferencesState() (resetSnapshot, string) {
	def := config.Defaults()
	v.stateMu.Lock()
	defer v.stateMu.Unlock()

	snap := resetSnapshot{
		def:         def,
		ws:          v.winSize,
		prevVP:      v.viewport,
		prevDPR:     v.dprOverride,
		prevQuality: v.settings.prefs.Quality,
		prevQUIC:    v.settings.prefs.QUIC,
		curCodec:    cmp.Or(v.settings.daemonStatus.Codec, v.settings.negotiatedCodec),
		probedGfx:   cmp.Or(v.settings.probedGraphicsMode, term.GraphicsModeInline),
	}
	v.settings.prefs = def
	v.settings.savedPrefs = def
	v.dprOverride = 0
	return snap, v.settings.configPath
}

func (v *viewerRuntime) persistResetDefaults(configPath string) {
	if configPath != "" {
		if _, err := config.Reset(configPath); err != nil {
			v.setSettingsFeedback(fmt.Sprintf("Save failed: %v", err), true)
			return
		}
	}
	v.setSettingsFeedback("Defaults restored", false)
}

func (v *viewerRuntime) syncResetClientConfig(def config.ViewerConfig, vp protocol.Viewport) {
	if v.settings.hooks.onDPRChanged != nil {
		v.settings.hooks.onDPRChanged(0, vp)
	}
	if v.settings.hooks.onQualityChanged != nil {
		v.settings.hooks.onQualityChanged(def.Quality)
	}
	if v.settings.hooks.onCodecChanged != nil {
		v.settings.hooks.onCodecChanged(def.EffectiveCodec())
	}
	if v.settings.hooks.onQUICChanged != nil {
		v.settings.hooks.onQUICChanged(!def.QUIC)
	}
}

func (v *viewerRuntime) shouldReconnectAfterReset(snap resetSnapshot) bool {
	if v.reconnect == nil {
		return false
	}
	local := v.isLocalSession()
	targetCodec := resolveEffectiveCodec(snap.def.Codec, local)
	codecChanged := snap.curCodec != "" && string(targetCodec) != snap.curCodec
	quicChanged := !local && snap.prevQUIC != snap.def.QUIC
	return codecChanged || quicChanged
}

func (v *viewerRuntime) sendResetHotControls(ctx context.Context, snap resetSnapshot, vp protocol.Viewport, dprChanged bool) {
	if dprChanged && vp.Width > 0 && vp.Height > 0 {
		_ = v.sess.SendControl(ctx, protocol.ControlMessage{
			Type:   protocol.MessageTypeResize,
			Resize: &vp,
		})
	}
	if snap.curCodec != string(media.CodecRaw) && snap.prevQuality != snap.def.Quality {
		_ = v.sess.SendControl(ctx, protocol.ControlMessage{
			Type:           protocol.MessageTypeStreamSettings,
			StreamSettings: &protocol.StreamSettings{Quality: snap.def.Quality},
		})
	}
}

func (v *viewerRuntime) triggerSettingsReconnect() {
	v.settings.reconnectRequested.Store(true)
	_ = v.sess.Close()
}

func codecSettingsItem(prefs config.ViewerConfig, local bool) term.SettingsItem {
	val := cmp.Or(prefs.Codec, config.Auto)
	note := ""
	if val == config.Auto {
		note = string(media.DefaultCodecForMode(local))
	}
	return term.SettingsItem{
		ID:    settingsItemCodec,
		Label: "Preferred Codec",
		Value: val,
		Note:  note,
		Kind:  term.SettingsItemStepper,
	}
}

func quicSettingsItem(prefs config.ViewerConfig, local bool) term.SettingsItem {
	val := "off"
	if prefs.QUIC {
		val = "on"
	}
	note := ""
	if local {
		note = "remote only"
	}
	return term.SettingsItem{
		ID:    settingsItemQUIC,
		Label: "QUIC Acceleration",
		Value: val,
		Note:  note,
		Kind:  term.SettingsItemToggle,
	}
}

func resetSettingsItem() term.SettingsItem {
	return term.SettingsItem{
		ID:    settingsItemReset,
		Label: "Reset to Defaults",
		Kind:  term.SettingsItemAction,
	}
}

func resolveEffectiveCodec(pref string, local bool) media.Codec {
	if pref == "" || pref == config.Auto {
		return media.DefaultCodecForMode(local)
	}
	return media.Codec(pref)
}

func (c *Client) updateCodec(codec media.Codec) {
	c.mu.Lock()
	c.cfg.Codec = codec
	c.mu.Unlock()
}

func (c *Client) updateDisableQUIC(disable bool) {
	c.mu.Lock()
	c.cfg.DisableQUIC = disable
	c.mu.Unlock()
}
