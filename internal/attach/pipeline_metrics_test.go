package attach

import (
	"testing"
	"time"
)

func TestViewerPipelineMetricsTracksDecodeRenderFPSAndDecay(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	m := newViewerPipelineMetrics(func() time.Time { return now })

	empty := m.snapshot()
	if empty.FramesDecoded != 0 || empty.HasDecode || empty.HasRender || empty.FPS != 0 {
		t.Fatalf("empty snapshot = %+v", empty)
	}

	// Simulate 10 frames at 100ms intervals (10 FPS).
	for i := range 10 {
		codec := "h264"
		if i == 9 {
			codec = "png"
		}
		m.recordDecode(codec, 2*time.Millisecond)
		m.recordRender(1 * time.Millisecond)
		if i < 9 {
			now = now.Add(100 * time.Millisecond)
		}
	}

	snap := m.snapshot()
	if snap.FramesDecoded != 10 || !snap.HasDecode || !snap.HasRender {
		t.Fatalf("snap counters = %+v", snap)
	}
	if snap.DecodeMs != 2 || snap.RenderMs != 1 {
		t.Fatalf("snap timings = decode=%.2f render=%.2f, want 2.00 / 1.00", snap.DecodeMs, snap.RenderMs)
	}
	// 10 frames over 900ms span => ~11.1 fps.
	if snap.FPS < 9.0 || snap.FPS > 12.0 {
		t.Fatalf("snap.FPS = %.1f, want ~10-11 fps", snap.FPS)
	}
	if snap.ActiveMode != "png" || snap.CodecFrames["h264"] != 9 || snap.CodecFrames["png"] != 1 {
		t.Fatalf("snap codecs = mode=%q map=%v", snap.ActiveMode, snap.CodecFrames)
	}

	// Verify rolling EWMA updates cleanly on slower frame.
	now = now.Add(100 * time.Millisecond)
	m.recordDecode("h264", 12*time.Millisecond)
	m.recordRender(6 * time.Millisecond)
	snap2 := m.snapshot()
	// alpha=0.2: dec = 0.2*12 + 0.8*2 = 4.0, ren = 0.2*6 + 0.8*1 = 2.0.
	if snap2.DecodeMs != 4 || snap2.RenderMs != 2 {
		t.Fatalf("snap2 EWMA = decode=%.2f render=%.2f, want 4.00 / 2.00", snap2.DecodeMs, snap2.RenderMs)
	}

	// After idle past window (> 2s), FPS decays cleanly to 0 while keeping last decode/render timings.
	now = now.Add(3 * time.Second)
	idle := m.snapshot()
	if idle.FPS != 0 {
		t.Fatalf("idle FPS = %.1f, want 0", idle.FPS)
	}
	if !idle.HasDecode || !idle.HasRender || idle.DecodeMs != 4 || idle.RenderMs != 2 {
		t.Fatalf("idle timings unexpectedly cleared: %+v", idle)
	}

	// Reset clears all state (e.g. on reconnect).
	m.reset()
	afterReset := m.snapshot()
	if afterReset.FramesDecoded != 0 || afterReset.HasDecode || afterReset.HasRender || afterReset.FPS != 0 || len(afterReset.CodecFrames) != 0 {
		t.Fatalf("afterReset = %+v, want zeroed snapshot", afterReset)
	}
}
