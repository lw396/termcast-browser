package term

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lw396/termcast-browser/internal/protocol"
)

type PipelineDiagnostics struct {
	Host          *protocol.PipelineMetrics
	FramesDecoded uint64
	DecodeMs      float64
	RenderMs      float64
	HasDecode     bool
	HasRender     bool
	FPS           float64
	ActiveMode    string
	CodecFrames   map[string]uint64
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
	modesField := statusField{"Modes", formatPipelineModes(p)}

	rows = append(rows,
		modalBodyRow{kind: modalRowDivider, title: "Pipeline"},
		modalBodyRow{kind: modalRowStatusSingle, left: hostField},
	)
	if innerW >= modalTwoColMinInnerW {
		return append(rows,
			modalBodyRow{kind: modalRowStatusPair, left: viewerField, right: fpsField},
			modalBodyRow{kind: modalRowStatusPair, left: queueField, right: modesField},
		)
	}
	return append(rows,
		modalBodyRow{kind: modalRowStatusSingle, left: viewerField},
		modalBodyRow{kind: modalRowStatusSingle, left: fpsField},
		modalBodyRow{kind: modalRowStatusSingle, left: queueField},
		modalBodyRow{kind: modalRowStatusSingle, left: modesField},
	)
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
	if p.Host != nil && len(p.Host.CodecFrames) > 0 {
		counts = p.Host.CodecFrames
	}
	if len(counts) == 0 {
		var hostMode string
		if p.Host != nil {
			hostMode = p.Host.ActiveMode
		}
		return cmp.Or(hostMode, p.ActiveMode, modalEmptyValue)
	}
	keys := slices.Sorted(maps.Keys(counts))
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s:%d", k, counts[k]))
	}
	return strings.Join(parts, " ")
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
