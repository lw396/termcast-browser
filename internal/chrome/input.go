package chrome

import (
	"context"
	json "encoding/json/v2"
	"fmt"

	"github.com/lw396/termcast-browser/internal/protocol"
)

func (c *Client) DispatchMouse(ctx context.Context, evt protocol.MouseEvent) error {
	sessionID, err := c.requireFocusedSession()
	if err != nil {
		return err
	}

	params, err := buildCDPMouseParams(evt)
	if err != nil {
		return err
	}
	c.noteInteraction()
	req := cdpRequest{
		Method:    "Input.dispatchMouseEvent",
		SessionID: sessionID,
		Params:    params,
	}
	if evt.Action == protocol.MouseMove {
		return c.sendAsync(ctx, req)
	}
	_, err = c.call(ctx, req)
	return err
}

func (c *Client) DispatchKey(ctx context.Context, evt protocol.KeyEvent) error {
	sessionID, err := c.requireFocusedSession()
	if err != nil {
		return err
	}

	params, err := buildCDPKeyParams(evt)
	if err != nil {
		return err
	}
	c.noteInteraction()
	_, err = c.call(ctx, cdpRequest{
		Method:    "Input.dispatchKeyEvent",
		SessionID: sessionID,
		Params:    params,
	})
	return err
}

func (c *Client) SetViewport(ctx context.Context, evt protocol.ResizeEvent) error {
	if evt.Width <= 0 || evt.Height <= 0 {
		return fmt.Errorf("chrome: invalid viewport %dx%d", evt.Width, evt.Height)
	}

	c.mu.Lock()
	sessionID := c.sessionID
	focused := c.pages[c.focusedPageID]
	isAgent := focused != nil && focused.kind == protocol.WorkspaceAgent
	zoom := c.zoomFactor
	if sessionID != "" && isAgent {
		c.lastViewport = evt
	}
	c.mu.Unlock()

	if sessionID == "" {
		return errNoFocusedPage
	}
	if isAgent {
		return nil
	}
	eff := effectiveViewport(evt, zoom)
	if err := c.applyViewportToSession(ctx, sessionID, eff); err != nil {
		return err
	}
	c.recordViewport(evt, eff)
	return nil
}

func (c *Client) applyViewportToSession(ctx context.Context, sessionID string, evt protocol.ResizeEvent) error {
	if evt.Width <= 0 || evt.Height <= 0 {
		return fmt.Errorf("chrome: invalid viewport %dx%d", evt.Width, evt.Height)
	}

	scale := evt.DeviceScaleFactor
	if scale <= 0 {
		scale = 1
	}
	c.syncUserWindowDisplay(ctx, sessionID, scale)
	_, err := c.call(ctx, cdpRequest{
		Method:    "Emulation.setDeviceMetricsOverride",
		SessionID: sessionID,
		Params: map[string]any{
			"width":             evt.Width,
			"height":            evt.Height,
			"deviceScaleFactor": scale,
			"mobile":            false,
		},
	})
	return err
}

func (c *Client) syncUserWindowDisplay(ctx context.Context, sessionID string, scale float64) {
	wantScreen := int8(1)
	left := 0
	if scale > 1 {
		wantScreen = 2
		left = headlessPrimaryScreenW
	}

	c.mu.Lock()
	targetID := c.sessionToPage[sessionID]
	page := c.pages[targetID]
	if targetID == "" || page == nil || page.kind != protocol.WorkspaceUser || c.windowScreen == wantScreen {
		c.mu.Unlock()
		return
	}
	if c.windowScreen == 0 && wantScreen == 1 {
		c.windowScreen = 1
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()

	raw, err := c.call(ctx, cdpRequest{
		Method: "Browser.getWindowForTarget",
		Params: map[string]any{"targetId": targetID},
	})
	if err != nil {
		return
	}
	var win struct {
		WindowID int64 `json:"windowId"`
	}
	if err := json.Unmarshal(raw, &win); err != nil || win.WindowID <= 0 {
		return
	}
	_, err = c.call(ctx, cdpRequest{
		Method: "Browser.setWindowBounds",
		Params: map[string]any{
			"windowId": win.WindowID,
			"bounds": map[string]any{
				"left":   left,
				"top":    0,
				"width":  defaultInitialWidth,
				"height": defaultInitialHeight,
			},
		},
	})
	if err != nil {
		return
	}
	c.mu.Lock()
	c.windowScreen = wantScreen
	c.mu.Unlock()
}

func buildCDPMouseParams(evt protocol.MouseEvent) (map[string]any, error) {
	cdpType, err := cdpMouseType(evt.Action)
	if err != nil {
		return nil, err
	}
	params := map[string]any{
		"type":      cdpType,
		"x":         evt.X,
		"y":         evt.Y,
		"modifiers": int(evt.Modifiers),
	}
	if evt.Action == protocol.MouseWheel {
		params["deltaX"] = evt.DeltaX
		params["deltaY"] = evt.DeltaY
		return params, nil
	}

	btn, mask := cdpMouseButton(evt.Button)
	params["button"] = btn
	switch evt.Action {
	case protocol.MouseDown:
		params["clickCount"] = 1
		params["buttons"] = mask
	case protocol.MouseUp:
		params["clickCount"] = 1
		params["buttons"] = 0
	case protocol.MouseMove:
		params["buttons"] = mask
	}
	return params, nil
}

func cdpMouseType(action protocol.MouseAction) (string, error) {
	switch action {
	case protocol.MouseMove:
		return "mouseMoved", nil
	case protocol.MouseDown:
		return "mousePressed", nil
	case protocol.MouseUp:
		return "mouseReleased", nil
	case protocol.MouseWheel:
		return "mouseWheel", nil
	default:
		return "", fmt.Errorf("chrome: unsupported mouse action %q", action)
	}
}

func cdpMouseButton(btn protocol.MouseButton) (string, int) {
	switch btn {
	case protocol.MouseButtonLeft:
		return "left", 1
	case protocol.MouseButtonRight:
		return "right", 2
	case protocol.MouseButtonMiddle:
		return "middle", 4
	default:
		return "none", 0
	}
}

func buildCDPKeyParams(evt protocol.KeyEvent) (map[string]any, error) {
	cdpType, err := cdpKeyType(evt.Action)
	if err != nil {
		return nil, err
	}
	params := map[string]any{
		"type":      cdpType,
		"modifiers": int(evt.Modifiers),
	}
	if evt.Key != "" {
		params["key"] = evt.Key
	}
	if evt.Code != "" {
		params["code"] = evt.Code
	}
	if vk := virtualKeyCode(evt.Key); vk > 0 {
		params["windowsVirtualKeyCode"] = vk
		params["nativeVirtualKeyCode"] = vk
	}
	if evt.Action == protocol.KeyRepeat {
		params["autoRepeat"] = true
	}
	if evt.Text != "" && evt.Action != protocol.KeyUp {
		params["text"] = evt.Text
		params["unmodifiedText"] = evt.Text
	}
	if cmds := editingCommandsForKey(evt); len(cmds) > 0 {
		params["commands"] = cmds
	}
	return params, nil
}

func editingCommandsForKey(evt protocol.KeyEvent) []string {
	if evt.Action != protocol.KeyDown {
		return nil
	}
	if evt.Modifiers != protocol.ModCtrl && evt.Modifiers != protocol.ModMeta {
		return nil
	}
	switch evt.Key {
	case "c", "C":
		return []string{"copy"}
	case "x", "X":
		return []string{"cut"}
	default:
		return nil
	}
}

func cdpKeyType(action protocol.KeyAction) (string, error) {
	switch action {
	case protocol.KeyDown, protocol.KeyRepeat:
		return "keyDown", nil
	case protocol.KeyUp:
		return "keyUp", nil
	default:
		return "", fmt.Errorf("chrome: unsupported key action %q", action)
	}
}

func virtualKeyCode(key string) int {
	if len(key) == 1 {
		ch := key[0]
		if ch >= 'a' && ch <= 'z' {
			return int(ch - 'a' + 'A')
		}
		if (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == ' ' {
			return int(ch)
		}
	}
	return specialVirtualKeyCode(key)
}

func specialVirtualKeyCode(key string) int {
	switch key {
	case "Backspace":
		return 8
	case "Tab":
		return 9
	case "Enter":
		return 13
	case "Shift":
		return 16
	case "Control":
		return 17
	case "Alt":
		return 18
	case "Escape":
		return 27
	case "PageUp":
		return 33
	case "PageDown":
		return 34
	case "End":
		return 35
	case "Home":
		return 36
	case "ArrowLeft":
		return 37
	case "ArrowUp":
		return 38
	case "ArrowRight":
		return 39
	case "ArrowDown":
		return 40
	case "Insert":
		return 45
	case "Delete":
		return 46
	default:
		return 0
	}
}
