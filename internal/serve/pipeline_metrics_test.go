package serve

import (
	"testing"
	"time"
)

func TestPipelineMetricsRollingAggregationAndCodecBreakdown(t *testing.T) {
	m := newPipelineMetrics()
	if snap := m.snapshot(); snap != nil {
		t.Fatalf("empty snapshot() = %+v, want nil", snap)
	}

	// First frame seeds EWMA directly without cold-start drag.
	m.record(frameMetricSample{
		codec:         "h264",
		captureWait:   10 * time.Millisecond,
		hasCapture:    true,
		encodeDur:     4 * time.Millisecond,
		hasEncode:     true,
		sendDur:       1 * time.Millisecond,
		queueDepth:    2,
		queueCapacity: 16,
		droppedFrames: 1,
	})
	snap1 := m.snapshot()
	if snap1 == nil {
		t.Fatal("snapshot() after 1 frame = nil")
	}
	if snap1.FramesSent != 1 || snap1.CaptureWaitMs != 10 || snap1.EncodeMs != 4 || snap1.SendMs != 1 {
		t.Fatalf("snap1 timings = %+v, want frames=1 cap=10 enc=4 send=1", snap1)
	}
	if snap1.QueueDepth != 2 || snap1.QueueCapacity != 16 || snap1.DroppedFrames != 1 {
		t.Fatalf("snap1 queue = %+v, want q=2/16 drop=1", snap1)
	}
	if snap1.ActiveMode != "h264" || snap1.CodecFrames["h264"] != 1 {
		t.Fatalf("snap1 codecs = mode=%q map=%v", snap1.ActiveMode, snap1.CodecFrames)
	}

	// Second frame (direct lossless PNG without video encode) updates capture/send EWMA and codec counts
	// without diluting encodeEWMA.
	m.record(frameMetricSample{
		codec:         "png",
		captureWait:   20 * time.Millisecond,
		hasCapture:    true,
		hasEncode:     false,
		sendDur:       6 * time.Millisecond,
		queueDepth:    0,
		queueCapacity: 16,
		droppedFrames: 1,
	})
	snap2 := m.snapshot()
	// EWMA alpha=0.2: cap = 0.2*20 + 0.8*10 = 12, enc unchanged = 4, send = 0.2*6 + 0.8*1 = 2.
	if snap2.FramesSent != 2 || snap2.CaptureWaitMs != 12 || snap2.EncodeMs != 4 || snap2.SendMs != 2 {
		t.Fatalf("snap2 timings = %+v, want frames=2 cap=12 enc=4 send=2", snap2)
	}
	if snap2.ActiveMode != "png" || snap2.CodecFrames["h264"] != 1 || snap2.CodecFrames["png"] != 1 {
		t.Fatalf("snap2 codecs = mode=%q map=%v", snap2.ActiveMode, snap2.CodecFrames)
	}

	// Third frame in tile mode is tracked generically.
	m.record(frameMetricSample{
		codec:         "tile",
		encodeDur:     500 * time.Nanosecond,
		hasEncode:     true,
		sendDur:       500 * time.Nanosecond,
		queueDepth:    1,
		queueCapacity: 16,
		droppedFrames: 3,
	})
	snap3 := m.snapshot()
	if snap3.FramesSent != 3 || snap3.ActiveMode != "tile" || snap3.CodecFrames["tile"] != 1 || snap3.DroppedFrames != 3 {
		t.Fatalf("snap3 = %+v", snap3)
	}

	// Mutating returned snapshot must not mutate internal state.
	snap3.CodecFrames["tile"] = 999
	if got := m.snapshot().CodecFrames["tile"]; got != 1 {
		t.Fatalf("snapshot mutation leaked: got %d, want 1", got)
	}
}

func TestPipelineMetricsPreservesSubMillisecondNonZeroDuration(t *testing.T) {
	m := newPipelineMetrics()
	m.record(frameMetricSample{
		codec:       "raw",
		captureWait: 2 * time.Microsecond,
		hasCapture:  true,
		encodeDur:   1 * time.Microsecond,
		hasEncode:   true,
		sendDur:     1 * time.Microsecond,
	})
	snap := m.snapshot()
	if snap.CaptureWaitMs != 0.01 || snap.EncodeMs != 0.01 || snap.SendMs != 0.01 {
		t.Fatalf("sub-millisecond snapshot = %+v, want 0.01ms floor for positive durations", snap)
	}
}
