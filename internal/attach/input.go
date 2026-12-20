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
	if v.in == nil {
		return
	}
	chunks := startInputReader(ctx, v.in)
	for {
		select {
		case <-ctx.Done():
			return
		case chunk, ok := <-chunks:
			if !ok {
				return
			}
			if len(chunk.data) > 0 && v.handleInputBytes(ctx, chunk.data, cancel) {
				return
			}
			if chunk.err != nil {
				return
			}
		}
	}
}

func (v *viewerRuntime) handleInputBytes(ctx context.Context, data []byte, cancel context.CancelFunc) bool {
	events, err := v.parser.FeedEvents(data)
	for _, ev := range coalesceInputEvents(events) {
		if sendErr := v.handleInputEvent(ctx, ev); sendErr != nil {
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

func coalesceInputEvents(events []term.InputEvent) []term.InputEvent {
	if len(events) <= 1 {
		return events
	}
	out := make([]term.InputEvent, 0, len(events))
	for _, ev := range events {
		if len(out) > 0 && mergeMouseInputEvent(&out[len(out)-1], ev) {
			continue
		}
		out = append(out, ev)
	}
	return out
}

func mergeMouseInputEvent(prev *term.InputEvent, next term.InputEvent) bool {
	if prev.Kind != term.InputEventControl || next.Kind != term.InputEventControl {
		return false
	}
	if prev.Control == nil || next.Control == nil {
		return false
	}
	if prev.Control.Type != protocol.MessageTypeMouse || next.Control.Type != protocol.MessageTypeMouse {
		return false
	}
	pm, nm := prev.Control.Mouse, next.Control.Mouse
	if pm == nil || nm == nil || pm.Action != nm.Action || pm.Modifiers != nm.Modifiers {
		return false
	}
	switch pm.Action {
	case protocol.MouseMove:
		if pm.Button != nm.Button {
			return false
		}
		cloned := *nm
		prev.Control = &protocol.ControlMessage{Type: protocol.MessageTypeMouse, Mouse: &cloned}
		return true
	case protocol.MouseWheel:
		merged := *pm
		merged.X = nm.X
		merged.Y = nm.Y
		merged.DeltaX += nm.DeltaX
		merged.DeltaY += nm.DeltaY
		prev.Control = &protocol.ControlMessage{Type: protocol.MessageTypeMouse, Mouse: &merged}
		return true
	default:
		return false
	}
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
		return v.handlePaste(ctx, ev.Paste)
	case term.InputEventControl:
		if ev.Control == nil {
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
			v.showToast(quitHintToastText, true)
		} else {
			v.scheduleCtrlCQuitHint()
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
