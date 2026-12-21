package protocol

import (
	json "encoding/json/v2"
	"strings"
	"testing"
)

func TestPipelineMetricsRoundTripAndBackwardCompatibility(t *testing.T) {
	orig := ControlMessage{
		Type: MessageTypeSessionStatus,
		SessionStatus: &SessionStatus{
			Codec:       "h264",
			Encoder:     "libx264",
			BitrateKbps: 2500,
			Quality:     "balanced",
			Pipeline: &PipelineMetrics{
				FramesSent:    45,
				CaptureWaitMs: 3.25,
				EncodeMs:      2.5,
				SendMs:        0.4,
				QueueDepth:    1,
				QueueCapacity: 16,
				DroppedFrames: 2,
				ActiveMode:    "h264",
				CodecFrames: map[string]uint64{
					"h264": 42,
					"png":  3,
				},
			},
		},
	}

	raw, err := orig.Marshal()
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	wire := string(raw)
	for _, want := range []string{
		`"pipeline":{`,
		`"frames_sent":45`,
		`"capture_wait_ms":3.25`,
		`"encode_ms":2.5`,
		`"send_ms":0.4`,
		`"queue_depth":1`,
		`"queue_capacity":16`,
		`"dropped_frames":2`,
		`"active_mode":"h264"`,
		`"codec_frames":{"h264":42,"png":3}`,
	} {
		if !strings.Contains(wire, want) {
			t.Fatalf("wire JSON %s missing %s", wire, want)
		}
	}

	got, err := UnmarshalControlMessage(raw)
	if err != nil {
		t.Fatalf("UnmarshalControlMessage() error = %v", err)
	}
	if got.SessionStatus == nil || !got.SessionStatus.Pipeline.Equal(orig.SessionStatus.Pipeline) {
		t.Fatalf("round-trip pipeline = %+v, want %+v", got.SessionStatus, orig.SessionStatus)
	}

	// Older Host Daemon payload without pipeline field unmarshals cleanly with Pipeline == nil.
	legacyWire := []byte(`{"type":"session_status","session_status":{"codec":"raw","encoder":"raw","quality":"balanced"}}`)
	legacyMsg, err := UnmarshalControlMessage(legacyWire)
	if err != nil {
		t.Fatalf("UnmarshalControlMessage(legacy) error = %v", err)
	}
	if legacyMsg.SessionStatus == nil || legacyMsg.SessionStatus.Pipeline != nil {
		t.Fatalf("legacy session_status = %+v, want nil Pipeline", legacyMsg.SessionStatus)
	}

	// Nil Pipeline is omitted on wire.
	omittedBytes, err := legacyMsg.Marshal()
	if err != nil {
		t.Fatalf("Marshal(legacy) error = %v", err)
	}
	if strings.Contains(string(omittedBytes), `"pipeline"`) {
		t.Fatalf("nil Pipeline should be omitted in %s", omittedBytes)
	}

	// Older Viewer struct without Pipeline field ignores unknown pipeline field cleanly.
	type legacySessionStatus struct {
		Codec       string `json:"codec,omitempty"`
		Encoder     string `json:"encoder,omitempty"`
		BitrateKbps int    `json:"bitrate_kbps,omitzero"`
		Quality     string `json:"quality,omitempty"`
	}
	type legacyControl struct {
		Type          MessageType          `json:"type"`
		SessionStatus *legacySessionStatus `json:"session_status,omitzero"`
	}
	var older legacyControl
	if err := json.Unmarshal(raw, &older); err != nil {
		t.Fatalf("older viewer unmarshal error = %v", err)
	}
	if older.SessionStatus == nil || older.SessionStatus.Codec != "h264" || older.SessionStatus.Encoder != "libx264" {
		t.Fatalf("older viewer decoded = %+v", older.SessionStatus)
	}
}

func TestPipelineMetricsCloneAndEqual(t *testing.T) {
	var nilMetrics *PipelineMetrics
	if nilMetrics.Clone() != nil {
		t.Fatal("nil.Clone() != nil")
	}
	if !nilMetrics.Equal(nil) {
		t.Fatal("nil.Equal(nil) = false")
	}

	src := &PipelineMetrics{
		FramesSent:    10,
		CaptureWaitMs: 1.5,
		EncodeMs:      2.0,
		SendMs:        0.2,
		QueueDepth:    0,
		QueueCapacity: 16,
		DroppedFrames: 0,
		ActiveMode:    "tile",
		CodecFrames:   map[string]uint64{"png": 1, "tile": 9},
	}
	if nilMetrics.Equal(src) || src.Equal(nil) {
		t.Fatal("nil vs non-nil Equal() = true")
	}

	cloned := src.Clone()
	if !src.Equal(cloned) {
		t.Fatalf("Clone() = %+v, not equal to %+v", cloned, src)
	}
	cloned.CodecFrames["tile"] = 99
	if src.CodecFrames["tile"] != 9 {
		t.Fatalf("mutating Clone().CodecFrames mutated original: %+v", src.CodecFrames)
	}
	if src.Equal(cloned) {
		t.Fatal("Equal() = true after mutating CodecFrames")
	}
}

func TestPipelineAndSessionStatusNetworkDiagnosticsRoundTrip(t *testing.T) {
	orig := ControlMessage{
		Type: MessageTypeSessionStatus,
		SessionStatus: &SessionStatus{
			Codec:        "h264",
			Encoder:      "libx264",
			Quality:      "balanced",
			LinkState:    "fast",
			AdaptiveTier: "ultra",
			Pipeline: &PipelineMetrics{
				FramesSent:    12,
				EstimatedKbps: 16500,
				RTTMs:         4.2,
				MinRTTMs:      2.1,
				CaptureFormat: "png",
				TargetFPS:     30,
				MotionScale:   0.75,
			},
		},
	}
	raw, err := orig.Marshal()
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	wire := string(raw)
	for _, want := range []string{
		`"link_state":"fast"`,
		`"adaptive_tier":"ultra"`,
		`"estimated_kbps":16500`,
		`"rtt_ms":4.2`,
		`"min_rtt_ms":2.1`,
		`"capture_format":"png"`,
		`"target_fps":30`,
		`"motion_scale":0.75`,
	} {
		if !strings.Contains(wire, want) {
			t.Fatalf("wire JSON %s missing %s", wire, want)
		}
	}
	got, err := UnmarshalControlMessage(raw)
	if err != nil {
		t.Fatalf("UnmarshalControlMessage() error = %v", err)
	}
	if got.SessionStatus == nil || got.SessionStatus.LinkState != "fast" || got.SessionStatus.AdaptiveTier != "ultra" {
		t.Fatalf("round-trip SessionStatus = %+v", got.SessionStatus)
	}
	if !got.SessionStatus.Pipeline.Equal(orig.SessionStatus.Pipeline) {
		t.Fatalf("round-trip Pipeline = %+v, want %+v", got.SessionStatus.Pipeline, orig.SessionStatus.Pipeline)
	}

	diff := orig.SessionStatus.Pipeline.Clone()
	diff.EstimatedKbps = 4000
	if orig.SessionStatus.Pipeline.Equal(diff) {
		t.Fatal("Equal() = true when EstimatedKbps differs")
	}

	// Zero-value optional diagnostics must be omitted on wire for legacy/raw sessions.
	empty := ControlMessage{
		Type: MessageTypeSessionStatus,
		SessionStatus: &SessionStatus{
			Codec:    "raw",
			Pipeline: &PipelineMetrics{FramesSent: 1},
		},
	}
	emptyRaw, err := empty.Marshal()
	if err != nil {
		t.Fatalf("Marshal(empty) error = %v", err)
	}
	emptyWire := string(emptyRaw)
	for _, omit := range []string{
		`"link_state"`, `"adaptive_tier"`, `"estimated_kbps"`,
		`"rtt_ms"`, `"min_rtt_ms"`, `"capture_format"`, `"target_fps"`, `"motion_scale"`,
	} {
		if strings.Contains(emptyWire, omit) {
			t.Fatalf("expected zero field %s omitted in %s", omit, emptyWire)
		}
	}
}
