package protocol

import "maps"

type PipelineMetrics struct {
	FramesSent    uint64            `json:"frames_sent,omitzero"`
	CaptureWaitMs float64           `json:"capture_wait_ms,omitzero"`
	EncodeMs      float64           `json:"encode_ms,omitzero"`
	SendMs        float64           `json:"send_ms,omitzero"`
	QueueDepth    int               `json:"queue_depth,omitzero"`
	QueueCapacity int               `json:"queue_capacity,omitzero"`
	DroppedFrames uint64            `json:"dropped_frames,omitzero"`
	ActiveMode    string            `json:"active_mode,omitempty"`
	CodecFrames   map[string]uint64 `json:"codec_frames,omitempty"`
	EstimatedKbps int               `json:"estimated_kbps,omitzero"`
	RTTMs         float64           `json:"rtt_ms,omitzero"`
	MinRTTMs      float64           `json:"min_rtt_ms,omitzero"`
	CaptureFormat string            `json:"capture_format,omitempty"`
	TargetFPS     int               `json:"target_fps,omitzero"`
	MotionScale   float64           `json:"motion_scale,omitzero"`
}

func (m *PipelineMetrics) Clone() *PipelineMetrics {
	if m == nil {
		return nil
	}
	cp := *m
	cp.CodecFrames = maps.Clone(m.CodecFrames)
	return &cp
}

func (m *PipelineMetrics) Equal(other *PipelineMetrics) bool {
	if m == nil || other == nil {
		return m == other
	}
	return m.FramesSent == other.FramesSent &&
		m.CaptureWaitMs == other.CaptureWaitMs &&
		m.EncodeMs == other.EncodeMs &&
		m.SendMs == other.SendMs &&
		m.QueueDepth == other.QueueDepth &&
		m.QueueCapacity == other.QueueCapacity &&
		m.DroppedFrames == other.DroppedFrames &&
		m.ActiveMode == other.ActiveMode &&
		maps.Equal(m.CodecFrames, other.CodecFrames) &&
		m.EstimatedKbps == other.EstimatedKbps &&
		m.RTTMs == other.RTTMs &&
		m.MinRTTMs == other.MinRTTMs &&
		m.CaptureFormat == other.CaptureFormat &&
		m.TargetFPS == other.TargetFPS &&
		m.MotionScale == other.MotionScale
}
