package attach

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"

	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/term"
)

func (v *viewerRuntime) pumpInput(ctx context.Context, cancel context.CancelFunc) {
	moves := newMouseMoveCoalescer(defaultMouseMoveInterval, nil)
	defer moves.close()

	for {
		select {
		case <-ctx.Done():
			return
		case <-moves.timerCh():
			if msg, ok := moves.flush(); ok {
				if v.sendCoalescedMove(ctx, msg, cancel) {
					return
				}
			}
		case chunk, ok := <-v.inputChunks:
			if !ok {
				v.inputChunks = nil
				return
			}
			if len(chunk.data) > 0 && v.handleInputBytes(ctx, chunk.data, moves, cancel) {
				return
			}
			if chunk.err != nil {
				v.inputChunks = nil
				return
			}
		}
	}
}

func (v *viewerRuntime) sendCoalescedMove(ctx context.Context, msg protocol.ControlMessage, cancel context.CancelFunc) bool {
	if v.isSettingsOpen() {
		return false
	}
	if err := v.handleControlInput(ctx, msg); err != nil {
		cancel()
		_ = v.sess.Close()
		return true
	}
	return false
}

func (v *viewerRuntime) handleInputBytes(ctx context.Context, data []byte, moves *mouseMoveCoalescer, cancel context.CancelFunc) bool {
	events, err := v.parser.FeedEvents(data)
	for _, ev := range term.CoalesceInputEvents(events) {
		if sendErr := v.dispatchInputEvent(ctx, ev, moves); sendErr != nil {
			if errors.Is(err, term.ErrExitRequested) {
				v.exitRequested.Store(true)
			}
			cancel()
			_ = v.sess.Close()
			return true
		}
		if v.settings.reconnectRequested.Load() {
			cancel()
			_ = v.sess.Close()
			return true
		}
	}
	if errors.Is(err, term.ErrExitRequested) {
		v.exitRequested.Store(true)
		cancel()
		_ = v.sess.Close()
		return true
	}
	return false
}

func (v *viewerRuntime) dispatchInputEvent(ctx context.Context, ev term.InputEvent, moves *mouseMoveCoalescer) error {
	if ev.Kind == term.InputEventControl && !v.isSettingsOpen() && ev.Control != nil && isCoalescableCanvasMouse(*ev.Control) {
		msg, sendNow := moves.submitMouse(*ev.Control)
		if !sendNow {
			return nil
		}
		return v.handleControlInput(ctx, msg)
	}
	if pending, ok := moves.flush(); ok && !v.isSettingsOpen() {
		if err := v.handleControlInput(ctx, pending); err != nil {
			return err
		}
	}
	return v.handleInputEvent(ctx, ev)
}

func (v *viewerRuntime) handleInputEvent(ctx context.Context, ev term.InputEvent) error {
	switch ev.Kind {
	case term.InputEventTopBarMouse:
		if ev.Mouse == nil {
			return nil
		}
		return v.handleTopBarMouse(ctx, *ev.Mouse)
	case term.InputEventShortcut:
		return v.handleShortcut(ctx, ev.Shortcut)
	case term.InputEventPaste:
		if v.isSettingsOpen() {
			return nil
		}
		return v.handlePaste(ctx, ev.Paste)
	case term.InputEventControl:
		if v.isSettingsOpen() {
			v.handleSettingsInputEvent(ctx, ev)
			return nil
		}
		if ev.Control == nil {
			return nil
		}
		if v.shouldSwallowModalMouseUp(*ev.Control) {
			return nil
		}
		return v.handleControlInput(ctx, *ev.Control)
	default:
		return nil
	}
}

func (v *viewerRuntime) handleTopBarMouse(ctx context.Context, m term.MouseCellEvent) error {
	if m.Action != protocol.MouseDown || m.Button != protocol.MouseButtonLeft {
		return nil
	}
	act := v.topBar.HitTest(m.Col, m.Row)
	if act.Kind == term.TopBarActionToggleSettings {
		v.toggleSettingsModal(ctx)
		return nil
	}
	if v.isSettingsOpen() {
		return nil
	}
	switch act.Kind {
	case term.TopBarActionFocusAddress:
		v.topBar.SetFocus(term.FocusAddressBar)
		_ = v.topBar.Render()
		return nil
	case term.TopBarActionCancelAddress:
		v.exitAddressFocusIfNeeded()
		return nil
	case term.TopBarActionSelectTab:
		v.exitAddressFocusIfNeeded()
		return v.sendTab(ctx, protocol.TabEvent{Action: protocol.TabSelect, PageID: act.PageID})
	case term.TopBarActionCloseTab:
		v.exitAddressFocusIfNeeded()
		return v.sendTab(ctx, protocol.TabEvent{Action: protocol.TabClose, PageID: act.PageID})
	case term.TopBarActionNewTab:
		v.exitAddressFocusIfNeeded()
		return v.sendTab(ctx, protocol.TabEvent{Action: protocol.TabNew})
	case term.TopBarActionBack:
		v.exitAddressFocusIfNeeded()
		return v.sendNavigate(ctx, protocol.NavigateEvent{Action: protocol.NavigateBack})
	case term.TopBarActionForward:
		v.exitAddressFocusIfNeeded()
		return v.sendNavigate(ctx, protocol.NavigateEvent{Action: protocol.NavigateForward})
	case term.TopBarActionReload:
		v.exitAddressFocusIfNeeded()
		return v.sendNavigate(ctx, protocol.NavigateEvent{Action: protocol.NavigateReload})
	case term.TopBarActionTogglePause:
		v.exitAddressFocusIfNeeded()
		paused := v.workspaceSnapshot().IsSpacePaused(act.Space)
		return v.sendTakeover(ctx, protocol.TakeoverEvent{Space: act.Space, Paused: !paused})
	default:
		return nil
	}
}

func (v *viewerRuntime) handleShortcut(ctx context.Context, sc term.ShortcutKind) error {
	if sc == term.ShortcutOpenSettings {
		v.toggleSettingsModal(ctx)
		return nil
	}
	if v.isSettingsOpen() {
		return nil
	}
	if sc == term.ShortcutFocusAddressBar {
		v.topBar.SetFocus(term.FocusAddressBar)
		_ = v.topBar.Render()
		return nil
	}
	if v.topBar.Focus() != term.FocusCanvas {
		return nil
	}
	ws := v.workspaceSnapshot()
	switch sc {
	case term.ShortcutNewTab:
		return v.sendTab(ctx, protocol.TabEvent{Action: protocol.TabNew})
	case term.ShortcutCloseTab:
		return v.sendTab(ctx, protocol.TabEvent{Action: protocol.TabClose, PageID: ws.FocusedPageID})
	case term.ShortcutNextTab:
		if nextID := ws.AdjacentPageID(1); nextID != "" {
			return v.sendTab(ctx, protocol.TabEvent{Action: protocol.TabSelect, PageID: nextID})
		}
	case term.ShortcutPrevTab:
		if prevID := ws.AdjacentPageID(-1); prevID != "" {
			return v.sendTab(ctx, protocol.TabEvent{Action: protocol.TabSelect, PageID: prevID})
		}
	case term.ShortcutTogglePause:
		focused, ok := ws.FocusedPage()
		if !ok || focused.Kind != protocol.WorkspaceAgent {
			return nil
		}
		return v.sendTakeover(ctx, protocol.TakeoverEvent{
			Space:  focused.EffectiveSpace(),
			Paused: !focused.AgentPaused,
		})
	case term.ShortcutZoomIn:
		return v.sendZoom(ctx, ws, protocol.ZoomIn)
	case term.ShortcutZoomOut:
		return v.sendZoom(ctx, ws, protocol.ZoomOut)
	case term.ShortcutZoomReset:
		return v.sendZoom(ctx, ws, protocol.ZoomReset)
	}
	return nil
}

func (v *viewerRuntime) handlePaste(ctx context.Context, text string) error {
	if text == "" {
		return nil
	}
	if v.topBar.Focus() == term.FocusAddressBar {
		v.topBar.InsertText(text)
		_ = v.topBar.Render()
		return nil
	}
	return v.sess.SendControl(ctx, protocol.ControlMessage{
		Type:  protocol.MessageTypePaste,
		Paste: &protocol.PasteEvent{Text: normalizePasteNewlines(text)},
	})
}

func normalizePasteNewlines(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	return strings.ReplaceAll(text, "\r", "\n")
}

func (v *viewerRuntime) handleControlInput(ctx context.Context, msg protocol.ControlMessage) error {
	if isPlainCtrlC(msg) {
		if v.topBar.Focus() == term.FocusAddressBar {
			v.toast.show(quitHintToastText, true)
		} else {
			v.toast.scheduleCtrlCQuitHint()
		}
	}
	if v.topBar.Focus() != term.FocusAddressBar {
		return v.sess.SendControl(ctx, msg)
	}
	if msg.Type == protocol.MessageTypeKey && msg.Key != nil {
		res := v.topBar.HandleAddressKey(*msg.Key)
		if res.Submitted {
			_ = v.topBar.Render()
			return v.sendNavigate(ctx, protocol.NavigateEvent{Action: protocol.NavigateURL, URL: res.SubmitURL})
		}
		if res.Canceled || res.Changed {
			_ = v.topBar.Render()
		}
		return nil
	}
	if msg.Type == protocol.MessageTypeMouse && msg.Mouse != nil && msg.Mouse.Action == protocol.MouseDown {
		v.exitAddressFocusIfNeeded()
	}
	return v.sess.SendControl(ctx, msg)
}

func isPlainCtrlC(msg protocol.ControlMessage) bool {
	if msg.Type != protocol.MessageTypeKey || msg.Key == nil {
		return false
	}
	k := msg.Key
	if k.Action != protocol.KeyDown || k.Modifiers != protocol.ModCtrl {
		return false
	}
	return k.Key == "c" || k.Key == "C"
}

func (v *viewerRuntime) exitAddressFocusIfNeeded() {
	if v.topBar.Focus() != term.FocusAddressBar {
		return
	}
	v.topBar.SetFocus(term.FocusCanvas)
	_ = v.topBar.Render()
}

func (v *viewerRuntime) sendNavigate(ctx context.Context, evt protocol.NavigateEvent) error {
	return v.sess.SendControl(ctx, protocol.ControlMessage{
		Type:     protocol.MessageTypeNavigate,
		Navigate: &evt,
	})
}

func (v *viewerRuntime) sendTab(ctx context.Context, evt protocol.TabEvent) error {
	return v.sess.SendControl(ctx, protocol.ControlMessage{
		Type: protocol.MessageTypeTab,
		Tab:  &evt,
	})
}

func (v *viewerRuntime) sendTakeover(ctx context.Context, evt protocol.TakeoverEvent) error {
	return v.sess.SendControl(ctx, protocol.ControlMessage{
		Type:     protocol.MessageTypeTakeover,
		Takeover: &evt,
	})
}

func (v *viewerRuntime) sendZoom(ctx context.Context, ws protocol.WorkspaceState, action protocol.ZoomAction) error {
	if focused, ok := ws.FocusedPage(); ok && focused.Kind != protocol.WorkspaceUser {
		return nil
	}
	return v.sess.SendControl(ctx, protocol.ControlMessage{
		Type: protocol.MessageTypeZoom,
		Zoom: &protocol.ZoomEvent{Action: action},
	})
}

type inputChunk struct {
	data []byte
	err  error
}

func startInputReader(ctx context.Context, r io.Reader) <-chan inputChunk {
	ch := make(chan inputChunk, 1)
	go func() {
		defer close(ch)
		buf := make([]byte, 4096)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				select {
				case ch <- inputChunk{data: bytes.Clone(buf[:n])}:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				select {
				case ch <- inputChunk{err: err}:
				case <-ctx.Done():
				}
				return
			}
		}
	}()
	return ch
}
