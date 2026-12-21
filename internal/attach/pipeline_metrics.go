package attach

import (
	"maps"
	"math"
	"sync"
	"time"
)

const (
	viewerEWMAAlpha   = 0.2
	viewerFPSWindow   = 2 * time.Second
	viewerMinFPSSpan  = 250 * time.Millisecond
	viewerFPSRingSize = 256
)

type viewerPipelineSnapshot struct {
	FramesDecoded uint64
	DecodeMs      float64
	RenderMs      float64
	HasDecode     bool
	HasRender     bool
	FPS           float64
	ActiveMode    string
	CodecFrames   map[string]uint64
}

type viewerEWMA struct {
	value       float64
	initialized bool
}

func (e *viewerEWMA) observe(d time.Duration) {
	if d < 0 {
		d = 0
	}
	ms := float64(d) / float64(time.Millisecond)
	if !e.initialized {
		e.value = ms
		e.initialized = true
		return
	}
	e.value = viewerEWMAAlpha*ms + (1-viewerEWMAAlpha)*e.value
}

func (e viewerEWMA) roundedMs() float64 {
	if !e.initialized {
		return 0
	}
	rounded := math.Round(e.value*100) / 100
	if rounded == 0 && e.value > 0 {
		return 0.01
	}
	return rounded
}

type viewerPipelineMetrics struct {
	mu            sync.Mutex
	now           func() time.Time
	framesDecoded uint64
	decodeEWMA    viewerEWMA
	renderEWMA    viewerEWMA
	ring          [viewerFPSRingSize]time.Time
	ringNext      int
	ringCount     int
	activeMode    string
	codecFrames   map[string]uint64
}

func newViewerPipelineMetrics(now func() time.Time) *viewerPipelineMetrics {
	if now == nil {
		now = time.Now
	}
	return &viewerPipelineMetrics{
		now:         now,
		codecFrames: make(map[string]uint64),
	}
}

func (m *viewerPipelineMetrics) recordDecode(codec string, dur time.Duration) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	m.framesDecoded++
	m.decodeEWMA.observe(dur)
	m.ring[m.ringNext] = m.now()
	m.ringNext = (m.ringNext + 1) % viewerFPSRingSize
	if m.ringCount < viewerFPSRingSize {
		m.ringCount++
	}
	if codec != "" {
		m.activeMode = codec
		m.codecFrames[codec]++
	}
}

func (m *viewerPipelineMetrics) recordRender(dur time.Duration) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	m.renderEWMA.observe(dur)
}

func (m *viewerPipelineMetrics) reset() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	m.framesDecoded = 0
	m.decodeEWMA = viewerEWMA{}
	m.renderEWMA = viewerEWMA{}
	clear(m.ring[:])
	m.ringNext = 0
	m.ringCount = 0
	m.activeMode = ""
	clear(m.codecFrames)
}

func (m *viewerPipelineMetrics) snapshot() viewerPipelineSnapshot {
	if m == nil {
		return viewerPipelineSnapshot{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	return viewerPipelineSnapshot{
		FramesDecoded: m.framesDecoded,
		DecodeMs:      m.decodeEWMA.roundedMs(),
		RenderMs:      m.renderEWMA.roundedMs(),
		HasDecode:     m.decodeEWMA.initialized,
		HasRender:     m.renderEWMA.initialized,
		FPS:           m.computeFPSLocked(m.now()),
		ActiveMode:    m.activeMode,
		CodecFrames:   maps.Clone(m.codecFrames),
	}
}

func (m *viewerPipelineMetrics) computeFPSLocked(now time.Time) float64 {
	var (
		count  int
		oldest time.Time
	)
	for i := range m.ringCount {
		ts := m.ring[i]
		age := now.Sub(ts)
		if age < 0 || age > viewerFPSWindow {
			continue
		}
		if count == 0 || ts.Before(oldest) {
			oldest = ts
		}
		count++
	}
	if count == 0 {
		return 0
	}
	var span time.Duration
	if count == 1 {
		span = max(now.Sub(oldest), time.Second)
	} else {
		span = min(viewerFPSWindow, max(now.Sub(oldest), viewerMinFPSSpan))
	}
	fps := float64(count) / span.Seconds()
	return math.Round(fps*10) / 10
}
