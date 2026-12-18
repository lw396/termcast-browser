package protocol

import "testing"

func TestControlMessageRoundTrip(t *testing.T) {
	orig := ControlMessage{
		Type: MessageTypeResize,
		Resize: &ResizeEvent{
			Width:             1280,
			Height:            720,
			DeviceScaleFactor: 2,
		},
	}

	raw, err := orig.Marshal()
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}

	got, err := UnmarshalControlMessage(raw)
	if err != nil {
		t.Fatalf("UnmarshalControlMessage() error = %v", err)
	}

	if got.Type != orig.Type {
		t.Fatalf("Type = %q, want %q", got.Type, orig.Type)
	}
	if got.Resize == nil || *got.Resize != *orig.Resize {
		t.Fatalf("Resize = %+v, want %+v", got.Resize, orig.Resize)
	}
	if got.Mouse != nil || got.Key != nil {
		t.Fatalf("expected nil Mouse and Key, got Mouse=%+v Key=%+v", got.Mouse, got.Key)
	}
}
