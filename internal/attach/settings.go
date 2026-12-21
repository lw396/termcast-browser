package attach

import (
	"cmp"
	"context"
	"fmt"

	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/term"
)

const (
	transportModeLocal = "LOCAL"
	transportModeSSH   = "SSH"
	transportModeQUIC  = "QUIC"
	localTargetLabel   = "local"
)

func (v *viewerRuntime) isSettingsOpen() bool {
	v.stateMu.Lock()
	defer v.stateMu.Unlock()
	return v.settingsOpen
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
	if v.settingsOpen {
		v.stateMu.Unlock()
		return
	}
	v.settingsOpen = true
	status := v.settingsStatusLocked()
	ws := v.effectiveWinSizeLocked()
	v.stateMu.Unlock()

	v.parser.SetModalMode(true)
	v.topBar.SetFocus(term.FocusSettings)
	_ = v.topBar.Render()
	_ = v.renderer.Clear()

	v.settingsModal.SetWinSize(ws)
	v.settingsModal.SetStatus(status)
	_ = v.settingsModal.Render()
}

func (v *viewerRuntime) closeSettingsModal(ctx context.Context) {
	v.renderMu.Lock()
	v.stateMu.Lock()
	if !v.settingsOpen {
		v.stateMu.Unlock()
		v.renderMu.Unlock()
		return
	}
	v.settingsOpen = false
	ws := v.effectiveWinSizeLocked()
	frame := v.lastFrame
	isAgent := v.focusedPage.Kind == protocol.WorkspaceAgent
	var tr term.CanvasTransform
	if frame != nil {
		tr = v.currentTransformLocked(frame.Width, frame.Height)
	}
	v.stateMu.Unlock()

	v.parser.SetModalMode(false)
	v.topBar.SetFocus(term.FocusCanvas)
	_ = v.topBar.Render()
	_ = term.ClearCanvas(v.out, v.theme, ws)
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
	if !v.settingsOpen {
		v.stateMu.Unlock()
		return
	}
	v.settingsOpen = false
	ws := v.effectiveWinSizeLocked()
	v.stateMu.Unlock()

	v.parser.SetModalMode(false)
	v.topBar.SetFocus(term.FocusCanvas)
	_ = v.topBar.Render()
	_ = term.ClearCanvas(v.out, v.theme, ws)
}

func (v *viewerRuntime) onQUICUpgraded() {
	v.renderMu.Lock()
	defer v.renderMu.Unlock()

	v.stateMu.Lock()
	v.transportMode = transportModeQUIC
	open := v.settingsOpen
	status := v.settingsStatusLocked()
	ws := v.effectiveWinSizeLocked()
	v.stateMu.Unlock()

	if !open {
		return
	}
	v.settingsModal.SetWinSize(ws)
	v.settingsModal.SetStatus(status)
	_ = v.settingsModal.Render()
}

func (v *viewerRuntime) refreshSettingsModal() {
	v.renderMu.Lock()
	defer v.renderMu.Unlock()
	v.refreshSettingsModalLocked()
}

func (v *viewerRuntime) refreshSettingsModalLocked() {
	v.stateMu.Lock()
	open := v.settingsOpen
	if !open {
		v.stateMu.Unlock()
		return
	}
	status := v.settingsStatusLocked()
	ws := v.effectiveWinSizeLocked()
	v.stateMu.Unlock()

	v.settingsModal.SetWinSize(ws)
	v.settingsModal.SetStatus(status)
	_ = v.settingsModal.Render()
}

func (v *viewerRuntime) handleSettingsInputEvent(ctx context.Context, ev term.InputEvent) {
	if ev.Control != nil && isPlainCtrlC(*ev.Control) {
		v.toast.show(quitHintToastText, true)
		return
	}
	if ev.Mouse != nil {
		act := v.settingsModal.HandleMouse(*ev.Mouse)
		if act.Kind == term.SettingsActionClose && ev.Mouse.Action == protocol.MouseDown {
			v.suppressModalMouseUp.Store(true)
		}
		v.applySettingsAction(ctx, act)
		return
	}
	if ev.Control != nil && ev.Control.Type == protocol.MessageTypeKey && ev.Control.Key != nil {
		v.applySettingsAction(ctx, v.settingsModal.HandleKey(*ev.Control.Key))
	}
}

func (v *viewerRuntime) applySettingsAction(ctx context.Context, act term.SettingsAction) {
	switch act.Kind {
	case term.SettingsActionClose:
		v.closeSettingsModal(ctx)
	case term.SettingsActionSelect:
		v.refreshSettingsModal()
	}
}

func (v *viewerRuntime) shouldSwallowModalMouseUp(msg protocol.ControlMessage) bool {
	if msg.Type != protocol.MessageTypeMouse || msg.Mouse == nil {
		return false
	}
	if msg.Mouse.Action == protocol.MouseUp {
		return v.suppressModalMouseUp.CompareAndSwap(true, false)
	}
	if msg.Mouse.Action == protocol.MouseDown {
		v.suppressModalMouseUp.Store(false)
	}
	return false
}

func (v *viewerRuntime) settingsStatusLocked() term.SettingsStatus {
	dpr := v.viewport.DeviceScaleFactor
	if dpr <= 0 {
		dpr = term.ResolveDPR(v.winSize, v.dprOverride)
	}
	return term.SettingsStatus{
		Transport:      cmp.Or(v.transportMode, v.baseTransport),
		Target:         v.targetHost,
		Codec:          v.negotiatedCodec,
		CanvasWidth:    v.canvasW,
		CanvasHeight:   v.canvasH,
		ViewportWidth:  v.viewport.Width,
		ViewportHeight: v.viewport.Height,
		EffectiveDPR:   dpr,
		GraphicsMode:   v.renderer.Mode(),
		Workspace:      formatWorkspaceLabel(v.focusedPage),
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
