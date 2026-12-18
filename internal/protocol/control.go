package protocol

import json "encoding/json/v2"

type MessageType string

const (
	MessageTypeMouse  MessageType = "mouse"
	MessageTypeKey    MessageType = "key"
	MessageTypeResize MessageType = "resize"
)

type Modifiers uint8

const (
	ModAlt Modifiers = 1 << iota
	ModCtrl
	ModMeta
	ModShift
)

type MouseAction string

const (
	MouseMove  MouseAction = "move"
	MouseDown  MouseAction = "down"
	MouseUp    MouseAction = "up"
	MouseWheel MouseAction = "wheel"
)

type MouseButton string

const (
	MouseButtonNone   MouseButton = "none"
	MouseButtonLeft   MouseButton = "left"
	MouseButtonMiddle MouseButton = "middle"
	MouseButtonRight  MouseButton = "right"
)

type MouseEvent struct {
	Action    MouseAction `json:"action"`
	Button    MouseButton `json:"button,omitempty"`
	X         float64     `json:"x"`
	Y         float64     `json:"y"`
	DeltaX    float64     `json:"delta_x,omitzero"`
	DeltaY    float64     `json:"delta_y,omitzero"`
	Modifiers Modifiers   `json:"modifiers,omitzero"`
}

type KeyAction string

const (
	KeyDown   KeyAction = "down"
	KeyUp     KeyAction = "up"
	KeyRepeat KeyAction = "repeat"
)

type KeyEvent struct {
	Action    KeyAction `json:"action"`
	Key       string    `json:"key,omitempty"`
	Code      string    `json:"code,omitempty"`
	Text      string    `json:"text,omitempty"`
	Modifiers Modifiers `json:"modifiers,omitzero"`
}

type ResizeEvent struct {
	Width             int     `json:"width"`
	Height            int     `json:"height"`
	DeviceScaleFactor float64 `json:"device_scale_factor,omitzero"`
}

type ControlMessage struct {
	Type   MessageType  `json:"type"`
	Mouse  *MouseEvent  `json:"mouse,omitzero"`
	Key    *KeyEvent    `json:"key,omitzero"`
	Resize *ResizeEvent `json:"resize,omitzero"`
}

func (m ControlMessage) Marshal() ([]byte, error) {
	return json.Marshal(m)
}

func UnmarshalControlMessage(data []byte) (ControlMessage, error) {
	var msg ControlMessage
	err := json.Unmarshal(data, &msg)
	return msg, err
}
