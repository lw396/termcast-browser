package serve

import (
	"maps"
	"math"
	"sync"
	"time"

	"github.com/lw396/termcast-browser/internal/protocol"
)

const pipelineEWMAAlpha = 0.2

type frameMetricSample struct {
	codec         string
	captureWait   time.Duration
	hasCapture    bool
	encodeDur     time.Duration
	hasEncode     bool
	sendDur       time.Duration
	queueDepth    int
	queueCapacity int
	droppedFrames uint64
}

type ewmaDuration struct {
	value       float64
	initialized bool
}

func (e *ewmaDuration) observe(d time.Duration) {
	if d < 0 {
		d = 0
	}
	ms := float64(d) / float64(time.Millisecond)
	if !e.initialized {
		e.value = ms
		e.initialized = true
		return
	}
	e.value = pipelineEWMAAlpha*ms + (1-pipelineEWMAAlpha)*e.value
}

func (e ewmaDuration) roundedMs() float64 {
	if !e.initialized {
		return 0
	}
	rounded := math.Round(e.value*100) / 100
	if rounded == 0 && e.value > 0 {
		return 0.01
	}
	return rounded
}

type pipelineMetrics struct {
	mu            sync.Mutex
	framesSent    uint64
	captureEWMA   ewmaDuration
	encodeEWMA    ewmaDuration
	sendEWMA      ewmaDuration
	queueDepth    int
	queueCapacity int
	droppedFrames uint64
	activeMode    string
	codecFrames   map[string]uint64
}

func newPipelineMetrics() *pipelineMetrics {
	return &pipelineMetrics{
		codecFrames: make(map[string]uint64),
	}
}

func (m *pipelineMetrics) record(s frameMetricSample) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	m.framesSent++
	if s.hasCapture {
		m.captureEWMA.observe(s.captureWait)
	}
	if s.hasEncode {
		m.encodeEWMA.observe(s.encodeDur)
	}
	m.sendEWMA.observe(s.sendDur)
	m.queueDepth = s.queueDepth
	m.queueCapacity = s.queueCapacity
	m.droppedFrames = s.droppedFrames
	if s.codec != "" {
		m.activeMode = s.codec
		m.codecFrames[s.codec]++
	}
}

func (m *pipelineMetrics) encodeMs() float64 {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.encodeEWMA.roundedMs()
}

func (m *pipelineMetrics) snapshot() *protocol.PipelineMetrics {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.framesSent == 0 {
		return nil
	}
	return &protocol.PipelineMetrics{
		FramesSent:    m.framesSent,
		CaptureWaitMs: m.captureEWMA.roundedMs(),
		EncodeMs:      m.encodeEWMA.roundedMs(),
		SendMs:        m.sendEWMA.roundedMs(),
		QueueDepth:    m.queueDepth,
		QueueCapacity: m.queueCapacity,
		DroppedFrames: m.droppedFrames,
		ActiveMode:    m.activeMode,
		CodecFrames:   maps.Clone(m.codecFrames),
	}
}
