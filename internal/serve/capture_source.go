package serve

import (
	"context"
	"sync"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
)

type captureSourceSpec struct {
	enabled  bool
	adaptive *sessionAdaptive
	onChange func(chrome.ScreencastFormat)
}

type captureSourceController struct {
	mu        sync.Mutex
	current   chrome.ScreencastFormat
	anchored  bool
	localized bool
	fastLink  bool
	adaptive  *sessionAdaptive
	onChange  func(chrome.ScreencastFormat)
}

func newCaptureSourceController(spec captureSourceSpec) *captureSourceController {
	if !spec.enabled || spec.adaptive == nil {
		return nil
	}
	ctrl := &captureSourceController{
		current:  chrome.ScreencastFormatJPEG,
		fastLink: isHealthyFastLink(spec.adaptive.snapshot()),
		adaptive: spec.adaptive,
		onChange: spec.onChange,
	}
	spec.adaptive.setCaptureDiagnostics(captureDiagnostics{format: string(chrome.ScreencastFormatJPEG)})
	spec.adaptive.addSnapshotListener(func(snap media.BWESnapshot) {
		ctrl.observeLink(snap)
	})
	return ctrl
}

func (c *captureSourceController) format() chrome.ScreencastFormat {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current
}

func (c *captureSourceController) isAnchored() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.anchored
}

func (c *captureSourceController) setAnchored(anchored bool) chrome.ScreencastFormat {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.anchored = anchored
	c.localized = false
	return c.reconcileLocked()
}

func (c *captureSourceController) noteLocalizedUpdate(anchored bool) chrome.ScreencastFormat {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.anchored = anchored
	c.localized = anchored
	return c.reconcileLocked()
}

func (c *captureSourceController) observeLink(snap media.BWESnapshot) chrome.ScreencastFormat {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fastLink = isHealthyFastLink(snap)
	return c.reconcileLocked()
}

func (c *captureSourceController) reset() chrome.ScreencastFormat {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.anchored = false
	c.localized = false
	return c.reconcileLocked()
}

func (c *captureSourceController) resetForLosslessRecovery(anchored bool) chrome.ScreencastFormat {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.anchored = anchored
	c.localized = false
	return c.reconcileLocked()
}

func (c *captureSourceController) reconcileLocked() chrome.ScreencastFormat {
	desired := chrome.ScreencastFormatJPEG
	if c.anchored && c.fastLink && c.localized {
		desired = chrome.ScreencastFormatPNG
	}
	if desired == c.current {
		return c.current
	}
	c.current = desired
	c.adaptive.setCaptureDiagnostics(captureDiagnostics{format: string(desired)})
	if c.onChange != nil {
		c.onChange(desired)
	}
	return desired
}

func isHealthyFastLink(snap media.BWESnapshot) bool {
	return snap.HasFeedback && snap.LinkState == media.LinkStateFast && !snap.Overusing
}

func publishLatestFormat(ch chan chrome.ScreencastFormat, format chrome.ScreencastFormat) {
	select {
	case ch <- format:
		return
	default:
	}
	select {
	case <-ch:
	default:
	}
	select {
	case ch <- format:
	default:
	}
}

type captureSourceWiring struct {
	ctrl     *captureSourceController
	formatCh chan chrome.ScreencastFormat
	resetCh  chan struct{}
}

func newCaptureSourceWiring(stream sessionStream) captureSourceWiring {
	if !stream.tileDiff || stream.adaptive == nil {
		return captureSourceWiring{}
	}
	formatCh := make(chan chrome.ScreencastFormat, 1)
	resetCh := make(chan struct{}, 1)
	ctrl := newCaptureSourceController(captureSourceSpec{
		enabled:  true,
		adaptive: stream.adaptive,
		onChange: func(format chrome.ScreencastFormat) {
			publishLatestFormat(formatCh, format)
		},
	})
	return captureSourceWiring{
		ctrl:     ctrl,
		formatCh: formatCh,
		resetCh:  resetCh,
	}
}

type sessionSourceOpts struct {
	anchorReqs <-chan struct{}
	capture    captureSourceWiring
}

func (w captureSourceWiring) captureOptions(stream sessionStream, anchorReqs <-chan struct{}) chrome.CaptureOptions {
	opts := chrome.CaptureOptions{
		Format:         stream.captureFormat,
		IdleLossless:   stream.idleLossless,
		AnchorRequests: anchorReqs,
	}
	if w.ctrl != nil {
		opts.FormatChanges = w.formatCh
		opts.OnFormatReset = w.onFormatReset
	}
	return opts
}

func (w captureSourceWiring) onFormatReset(chrome.ScreencastFormat) {
	if w.ctrl == nil {
		return
	}
	w.ctrl.reset()
	signalNonBlocking(w.resetCh)
}

func (s *videoPumpState) syncCaptureSource() {
	s.pump.captureSource.setAnchored(s.tile.hasAnchor())
}

func (s *videoPumpState) noteLocalizedCapture() {
	s.pump.captureSource.noteLocalizedUpdate(s.tile.hasAnchor())
}

func (s *videoPumpState) syncLosslessRecoveryCaptureSource() {
	s.pump.captureSource.resetForLosslessRecovery(s.tile.hasAnchor())
}

func (s *videoPumpState) resetCaptureSource() {
	s.pump.captureSource.reset()
}

func (s *videoPumpState) handleCaptureReset(ctx context.Context) error {
	s.tile.invalidate()
	s.pump.captureSource.reset()
	if s.pump.onStatusCheck != nil {
		return s.pump.onStatusCheck(ctx)
	}
	return nil
}
