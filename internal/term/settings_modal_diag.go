package term

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/lw396/termcast-browser/internal/protocol"
)

type ViewerPipelineMetrics struct {
	FramesDecoded uint64
	DecodeMs      float64
	RenderMs      float64
	HasDecode     bool
	HasRender     bool
	FPS           float64
	ActiveMode    string
	CodecFrames   map[string]uint64
}

type PipelineDiagnostics struct {
	Host *protocol.PipelineMetrics
	ViewerPipelineMetrics
}

func clonePipelineDiagnostics(p PipelineDiagnostics) PipelineDiagnostics {
	p.Host = p.Host.Clone()
	p.CodecFrames = maps.Clone(p.CodecFrames)
	return p
}

func (m *SettingsModal) appendPipelineRowsLocked(rows []modalBodyRow, innerW int) []modalBodyRow {
	p := m.status.Pipeline
	hostField := statusField{"Host", formatHostPipeline(p.Host)}
	viewerField := statusField{"Viewer", formatViewerPipeline(p)}
	fpsField := statusField{"FPS", formatPipelineFPS(p)}
	queueField := statusField{"Queue", formatPipelineQueue(p.Host)}
	captureVal := formatPipelineCapture(p.Host)
	networkVal := formatPipelineNetwork(m.status.LinkState, p.Host)
	modesField := statusField{"Modes", formatPipelineModes(p)}

	rows = append(rows,
		modalBodyRow{kind: modalRowDivider, title: "Pipeline"},
		modalBodyRow{kind: modalRowStatusSingle, left: hostField},
	)
	if innerW >= modalTwoColMinInnerW {
		rows = append(rows, modalBodyRow{kind: modalRowStatusPair, left: viewerField, right: fpsField})
		if captureVal != "" {
			rows = append(rows, modalBodyRow{kind: modalRowStatusPair, left: queueField, right: statusField{"Capture", captureVal}})
		} else {
			rows = append(rows, modalBodyRow{kind: modalRowStatusSingle, left: queueField})
		}
		if networkVal != "" {
			rows = append(rows, modalBodyRow{kind: modalRowStatusSingle, left: statusField{"Network", networkVal}})
		}
		return append(rows, modalBodyRow{kind: modalRowStatusSingle, left: modesField})
	}
	rows = append(rows,
		modalBodyRow{kind: modalRowStatusSingle, left: viewerField},
		modalBodyRow{kind: modalRowStatusSingle, left: fpsField},
		modalBodyRow{kind: modalRowStatusSingle, left: queueField},
	)
	if captureVal != "" {
		rows = append(rows, modalBodyRow{kind: modalRowStatusSingle, left: statusField{"Capture", captureVal}})
	}
	if networkVal != "" {
		rows = append(rows, modalBodyRow{kind: modalRowStatusSingle, left: statusField{"Network", networkVal}})
	}
	return append(rows, modalBodyRow{kind: modalRowStatusSingle, left: modesField})
}

func formatHostPipeline(h *protocol.PipelineMetrics) string {
	if h == nil || h.FramesSent == 0 {
		return modalEmptyValue
	}
	return fmt.Sprintf("cap %s · enc %s · send %s",
		formatDiagMs(h.CaptureWaitMs),
		formatDiagMs(h.EncodeMs),
		formatDiagMs(h.SendMs),
	)
}

func formatViewerPipeline(p PipelineDiagnostics) string {
	if !p.HasDecode && !p.HasRender {
		return modalEmptyValue
	}
	return fmt.Sprintf("dec %s · ren %s",
		formatDiagMsOpt(p.DecodeMs, p.HasDecode),
		formatDiagMsOpt(p.RenderMs, p.HasRender),
	)
}

func formatPipelineFPS(p PipelineDiagnostics) string {
	if !p.HasDecode && p.FramesDecoded == 0 {
		return modalEmptyValue
	}
	return fmt.Sprintf("%.1f fps", p.FPS)
}

func formatPipelineQueue(h *protocol.PipelineMetrics) string {
	if h == nil {
		return modalEmptyValue
	}
	if h.QueueCapacity > 0 {
		return fmt.Sprintf("%d/%d · drop %d", h.QueueDepth, h.QueueCapacity, h.DroppedFrames)
	}
	return fmt.Sprintf("%d · drop %d", h.QueueDepth, h.DroppedFrames)
}

func formatPipelineModes(p PipelineDiagnostics) string {
	counts := p.CodecFrames
	var activeMode string
	if p.Host != nil {
		if len(p.Host.CodecFrames) > 0 {
			counts = p.Host.CodecFrames
		}
		activeMode = p.Host.ActiveMode
	}
	activeMode = cmp.Or(activeMode, p.ActiveMode)
	if len(counts) == 0 {
		return cmp.Or(activeMode, modalEmptyValue)
	}
	keys := slices.Sorted(maps.Keys(counts))
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s:%d", k, counts[k]))
	}
	breakdown := strings.Join(parts, " ")
	if activeMode == "" {
		return breakdown
	}
	return fmt.Sprintf("%s (%s)", activeMode, breakdown)
}

func formatDiagMs(ms float64) string {
	if ms <= 0 {
		return modalEmptyValue
	}
	if ms < 0.1 {
		return fmt.Sprintf("%.2fms", ms)
	}
	if ms < 10 {
		return fmt.Sprintf("%.1fms", ms)
	}
	return fmt.Sprintf("%.0fms", ms)
}

func formatDiagMsOpt(ms float64, present bool) string {
	if !present {
		return modalEmptyValue
	}
	if ms <= 0 {
		return "0ms"
	}
	return formatDiagMs(ms)
}

func formatPipelineNetwork(linkState string, h *protocol.PipelineMetrics) string {
	var parts []string
	if linkState != "" {
		parts = append(parts, linkState)
	}
	if h != nil {
		if rttPart := formatNetworkRTT(h.RTTMs, h.MinRTTMs); rttPart != "" {
			parts = append(parts, rttPart)
		}
		if h.EstimatedKbps > 0 {
			parts = append(parts, formatBandwidthKbps(h.EstimatedKbps))
		}
	}
	return strings.Join(parts, " · ")
}

func formatNetworkRTT(rttMs, minRTTMs float64) string {
	if rttMs <= 0 && minRTTMs <= 0 {
		return ""
	}
	if rttMs > 0 && minRTTMs > 0 {
		return fmt.Sprintf("rtt %s (min %s)", formatDiagMs(rttMs), formatDiagMs(minRTTMs))
	}
	if rttMs > 0 {
		return "rtt " + formatDiagMs(rttMs)
	}
	return "min rtt " + formatDiagMs(minRTTMs)
}

func formatBandwidthKbps(kbps int) string {
	if kbps >= 1000 {
		return fmt.Sprintf("%.1f Mbps", float64(kbps)/1000.0)
	}
	return fmt.Sprintf("%d kbps", kbps)
}

func formatPipelineCapture(h *protocol.PipelineMetrics) string {
	if h == nil {
		return ""
	}
	var parts []string
	if h.CaptureFormat != "" {
		parts = append(parts, h.CaptureFormat)
	}
	if h.TargetFPS > 0 {
		parts = append(parts, fmt.Sprintf("%dfps", h.TargetFPS))
	}
	if h.MotionScale > 0 && h.MotionScale < 0.999 {
		parts = append(parts, fmt.Sprintf("%d%%", int(math.Round(h.MotionScale*100))))
	}
	return strings.Join(parts, " · ")
}
