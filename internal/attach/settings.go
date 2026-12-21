package attach

import (
	"cmp"
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/lw396/termcast-browser/internal/config"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/term"
)

const (
	transportModeLocal = "LOCAL"
	transportModeSSH   = "SSH"
	transportModeQUIC  = "QUIC"
	localTargetLabel   = "local"
)

type settingsHooks struct {
	onDPRChanged     func(float64, protocol.Viewport)
	onQualityChanged func(string)
	onCodecChanged   func(media.Codec)
	onQUICChanged    func(bool)
}

type settingsState struct {
	modal                *term.SettingsModal
	baseTransport        string
	targetHost           string
	configPath           string
	probedGraphicsMode   term.GraphicsMode
	hooks                settingsHooks
	reconnectRequested   atomic.Bool
	suppressModalMouseUp atomic.Bool

	prefs           config.ViewerConfig
	savedPrefs      config.ViewerConfig
	open            bool
	feedbackTimer   *time.Timer
	feedbackSeq     uint64
	feedbackStopped bool
	transportMode   string
	negotiatedCodec string
	daemonStatus    protocol.SessionStatus
}

func (c *Client) newSettingsState(setup runtimeSetup, theme term.Theme, negotiatedCodec string) settingsState {
	modal := term.NewSettingsModal(setup.out)
	modal.SetTheme(theme)
	modal.SetWinSize(setup.initialWS)

	baseTransport := transportModeSSH
	targetHost := c.cfg.Host
	if c.isLocal() {
		baseTransport = transportModeLocal
		targetHost = localTargetLabel
	}
	runtimePrefs := c.initialPreferences()
	return settingsState{
		modal:              modal,
		baseTransport:      baseTransport,
		targetHost:         targetHost,
		configPath:         c.cfg.ConfigPath,
		probedGraphicsMode: cmp.Or(setup.probeRes.Mode, term.GraphicsModeInline),
		hooks: settingsHooks{
			onDPRChanged:     c.updateDPR,
			onQualityChanged: c.updateQuality,
			onCodecChanged:   c.updateCodec,
			onQUICChanged:    c.updateDisableQUIC,
		},
		prefs:           runtimePrefs,
		savedPrefs:      c.initialSavedPreferences(runtimePrefs),
		transportMode:   baseTransport,
		negotiatedCodec: negotiatedCodec,
	}
}

func (v *viewerRuntime) isSettingsOpen() bool {
	v.stateMu.Lock()
	defer v.stateMu.Unlock()
	return v.settings.open
}

func (v *viewerRuntime) toggleSettingsModal(ctx context.Context) {
	if v.isSettingsOpen() {
		v.closeSettingsModal(ctx)
		return
	}
	v.openSettingsModal()
}

func (v *viewerRuntime) openSettingsModal() {
	v.renderMu.Lock()
	defer v.renderMu.Unlock()

	v.stateMu.Lock()
	if v.settings.open {
		v.stateMu.Unlock()
		return
	}
	v.settings.open = true
	status := v.settingsStatusLocked()
	items := v.settingsItemsLocked()
	ws := v.effectiveWinSizeLocked()
	v.stateMu.Unlock()

	v.parser.SetModalMode(true)
	v.topBar.SetFocus(term.FocusSettings)
	_ = v.topBar.Render()
	_ = v.renderer.Clear()

	v.settings.modal.SetWinSize(ws)
	v.settings.modal.SetStatus(status)
	v.settings.modal.SetItems(items)
	v.recordModalDiagSnapshotLocked(status.Pipeline)
	_ = v.settings.modal.Render()
}

func (v *viewerRuntime) closeSettingsModal(ctx context.Context) {
	v.renderMu.Lock()
	v.stateMu.Lock()
	if !v.settings.open {
		v.stateMu.Unlock()
		v.renderMu.Unlock()
		return
	}
	v.settings.open = false
	v.cancelSettingsFeedbackLocked()
	ws := v.effectiveWinSizeLocked()
	frame := v.lastFrame
	isAgent := v.focusedPage.Kind == protocol.WorkspaceAgent
	var tr term.CanvasTransform
	if frame != nil {
		tr = v.currentTransformLocked(frame.Width, frame.Height)
	}
	v.stateMu.Unlock()

	v.teardownSettingsModalLocked(ws)
	if frame != nil {
		_ = v.renderFrameWithTransformLocked(frame, tr, isAgent)
	}
	v.renderMu.Unlock()

	if frame == nil {
		v.maybeSendPLI(ctx, "modal_close")
	}
}

func (v *viewerRuntime) closeSettingsModalForDisconnect() {
	v.renderMu.Lock()
	defer v.renderMu.Unlock()

	v.stateMu.Lock()
	if !v.settings.open {
		v.stateMu.Unlock()
		return
	}
	v.settings.open = false
	v.cancelSettingsFeedbackLocked()
	ws := v.effectiveWinSizeLocked()
	v.stateMu.Unlock()

	v.teardownSettingsModalLocked(ws)
}

func (v *viewerRuntime) teardownSettingsModalLocked(ws term.WinSize) {
	v.settings.modal.ClearFeedback()
	v.parser.SetModalMode(false)
	v.topBar.SetFocus(term.FocusCanvas)
	_ = v.topBar.Render()
	_ = term.ClearCanvas(v.out, v.theme, ws)
}

func (v *viewerRuntime) onQUICUpgraded() {
	v.networkFeedback.reset(v.networkFeedback.isEnabled())
	v.renderMu.Lock()
	defer v.renderMu.Unlock()

	v.stateMu.Lock()
	v.settings.transportMode = transportModeQUIC
	open := v.settings.open
	v.stateMu.Unlock()

	if open {
		v.refreshSettingsModalLocked()
	}
}

func (v *viewerRuntime) applySessionStatus(status protocol.SessionStatus) {
	v.renderMu.Lock()
	defer v.renderMu.Unlock()

	v.stateMu.Lock()
	v.settings.daemonStatus = status
	open := v.settings.open
	v.stateMu.Unlock()

	if open {
		v.refreshSettingsModalLocked()
	}
}

func (v *viewerRuntime) refreshSettingsModal() {
	v.renderMu.Lock()
	defer v.renderMu.Unlock()
	v.refreshSettingsModalLocked()
}

func (v *viewerRuntime) refreshSettingsModalLocked() {
	v.stateMu.Lock()
	open := v.settings.open
	if !open {
		v.stateMu.Unlock()
		return
	}
	status := v.settingsStatusLocked()
	items := v.settingsItemsLocked()
	ws := v.effectiveWinSizeLocked()
	v.stateMu.Unlock()

	v.settings.modal.SetWinSize(ws)
	v.settings.modal.SetStatus(status)
	v.settings.modal.SetItems(items)
	v.recordModalDiagSnapshotLocked(status.Pipeline)
	_ = v.settings.modal.Render()
}

func (v *viewerRuntime) recordModalDiagSnapshotLocked(p term.PipelineDiagnostics) {
	v.lastModalDiagRefresh = time.Now()
	v.lastModalFPS = p.FPS
	v.lastModalFrames = p.FramesDecoded
}

func (v *viewerRuntime) watchModalDiagnostics(ctx context.Context) {
	ticker := time.NewTicker(modalDiagRefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			v.refreshSettingsModalIfDiagChanged()
		}
	}
}

func (v *viewerRuntime) refreshSettingsModalIfDiagChanged() {
	if !v.isSettingsOpen() {
		return
	}
	v.renderMu.Lock()
	defer v.renderMu.Unlock()
	if !v.isSettingsOpen() {
		return
	}
	snap := v.metrics.snapshot()
	if snap.FPS == v.lastModalFPS && snap.FramesDecoded == v.lastModalFrames {
		return
	}
	v.refreshSettingsModalLocked()
}

func (v *viewerRuntime) handleSettingsInputEvent(ctx context.Context, ev term.InputEvent) {
	if ev.Control != nil && isPlainCtrlC(*ev.Control) {
		v.toast.show(quitHintToastText, true)
		return
	}
	if ev.Mouse != nil {
		act := v.settings.modal.HandleMouse(*ev.Mouse)
		if act.Kind == term.SettingsActionClose && ev.Mouse.Action == protocol.MouseDown {
			v.settings.suppressModalMouseUp.Store(true)
		}
		v.applySettingsAction(ctx, act)
		return
	}
	if ev.Control != nil && ev.Control.Type == protocol.MessageTypeKey && ev.Control.Key != nil {
		v.applySettingsAction(ctx, v.settings.modal.HandleKey(*ev.Control.Key))
	}
}

func (v *viewerRuntime) setSettingsFeedback(text string, isError bool) {
	v.settings.modal.SetFeedback(text, isError)

	v.stateMu.Lock()
	defer v.stateMu.Unlock()
	v.cancelSettingsFeedbackLocked()
	if isError || v.settings.feedbackStopped {
		return
	}
	seq := v.settings.feedbackSeq
	v.settings.feedbackTimer = time.AfterFunc(defaultToastDuration, func() {
		v.clearSettingsFeedbackIfCurrent(seq)
	})
}

func (v *viewerRuntime) clearSettingsFeedbackIfCurrent(seq uint64) {
	v.renderMu.Lock()
	defer v.renderMu.Unlock()

	v.stateMu.Lock()
	if v.settings.feedbackStopped || v.settings.feedbackSeq != seq {
		v.stateMu.Unlock()
		return
	}
	open := v.settings.open
	v.settings.feedbackTimer = nil
	v.stateMu.Unlock()

	v.settings.modal.ClearFeedback()
	if open {
		v.refreshSettingsModalLocked()
	}
}

func (v *viewerRuntime) cancelSettingsFeedbackLocked() {
	v.settings.feedbackSeq++
	if v.settings.feedbackTimer != nil {
		v.settings.feedbackTimer.Stop()
		v.settings.feedbackTimer = nil
	}
}

func (v *viewerRuntime) stopSettingsFeedback() {
	v.stateMu.Lock()
	v.settings.feedbackStopped = true
	v.cancelSettingsFeedbackLocked()
	v.stateMu.Unlock()
}

func (v *viewerRuntime) shouldSwallowModalMouseUp(msg protocol.ControlMessage) bool {
	if msg.Type != protocol.MessageTypeMouse || msg.Mouse == nil {
		return false
	}
	if msg.Mouse.Action == protocol.MouseUp {
		return v.settings.suppressModalMouseUp.CompareAndSwap(true, false)
	}
	if msg.Mouse.Action == protocol.MouseDown {
		v.settings.suppressModalMouseUp.Store(false)
	}
	return false
}

func (v *viewerRuntime) settingsStatusLocked() term.SettingsStatus {
	dpr := v.viewport.DeviceScaleFactor
	if dpr <= 0 {
		dpr = term.ResolveDPR(v.winSize, v.dprOverride)
	}
	codec := cmp.Or(v.settings.daemonStatus.Codec, v.settings.negotiatedCodec)
	return term.SettingsStatus{
		Transport:      cmp.Or(v.settings.transportMode, v.settings.baseTransport),
		Target:         v.settings.targetHost,
		Codec:          codec,
		Encoder:        v.settings.daemonStatus.Encoder,
		Chroma:         v.settings.daemonStatus.Chroma,
		BitrateKbps:    v.settings.daemonStatus.BitrateKbps,
		LinkState:      v.settings.daemonStatus.LinkState,
		AdaptiveTier:   v.settings.daemonStatus.AdaptiveTier,
		CanvasWidth:    v.canvasW,
		CanvasHeight:   v.canvasH,
		ViewportWidth:  v.viewport.Width,
		ViewportHeight: v.viewport.Height,
		EffectiveDPR:   dpr,
		GraphicsMode:   v.renderer.Mode(),
		CDPProxyAddr:   v.settings.daemonStatus.CDPProxyAddr,
		ProfileDir:     v.settings.daemonStatus.ProfileDir,
		Workspace:      formatWorkspaceLabel(v.focusedPage),
		Pipeline: term.PipelineDiagnostics{
			Host:                  v.settings.daemonStatus.Pipeline,
			ViewerPipelineMetrics: v.metrics.snapshot(),
		},
	}
}

func (v *viewerRuntime) effectiveWinSizeLocked() term.WinSize {
	if v.winSize.Cols > 0 && v.winSize.Rows > 0 {
		return v.winSize
	}
	return term.WinSize{Cols: 80, Rows: 24}
}

func formatWorkspaceLabel(page protocol.PageSummary) string {
	if page.Kind == protocol.WorkspaceAgent {
		if space := page.EffectiveSpace(); space != "" {
			return fmt.Sprintf("Agent Space (%s)", space)
		}
		return "Agent Space"
	}
	return "User Space"
}
