package chrome

import (
	"context"
	"math"

	"github.com/lw396/termcast-browser/internal/protocol"
)

var zoomSteps = []float64{0.5, 0.67, 0.75, 0.8, 0.9, 1.0, 1.1, 1.25, 1.5, 1.75, 2.0, 2.5, 3.0}

const zoomEpsilon = 1e-6

func nextZoomFactor(current float64, action protocol.ZoomAction) float64 {
	if current <= 0 {
		current = 1.0
	}
	switch action {
	case protocol.ZoomReset:
		return 1.0
	case protocol.ZoomIn:
		for _, step := range zoomSteps {
			if step > current+zoomEpsilon {
				return step
			}
		}
		return zoomSteps[len(zoomSteps)-1]
	case protocol.ZoomOut:
		for i := len(zoomSteps) - 1; i >= 0; i-- {
			if zoomSteps[i] < current-zoomEpsilon {
				return zoomSteps[i]
			}
		}
		return zoomSteps[0]
	default:
		return current
	}
}

func effectiveViewport(base protocol.ResizeEvent, zoom float64) protocol.ResizeEvent {
	if base.Width <= 0 || base.Height <= 0 {
		return base
	}
	baseDPR := base.DeviceScaleFactor
	if baseDPR <= 0 {
		baseDPR = 1
	}
	if zoom <= 0 || math.Abs(zoom-1.0) < zoomEpsilon {
		return protocol.ResizeEvent{
			Width:             base.Width,
			Height:            base.Height,
			DeviceScaleFactor: baseDPR,
		}
	}
	return protocol.ResizeEvent{
		Width:             max(2, int(math.Round(float64(base.Width)/zoom))),
		Height:            max(2, int(math.Round(float64(base.Height)/zoom))),
		DeviceScaleFactor: baseDPR * zoom,
	}
}

func physicalViewportSize(vp protocol.ResizeEvent) pageMetrics {
	if vp.Width <= 0 || vp.Height <= 0 {
		return pageMetrics{}
	}
	dpr := vp.DeviceScaleFactor
	if dpr <= 0 {
		dpr = 1
	}
	return pageMetrics{
		width:  max(2, int(math.Round(float64(vp.Width)*dpr))),
		height: max(2, int(math.Round(float64(vp.Height)*dpr))),
	}
}

func (c *Client) Zoom(ctx context.Context, action protocol.ZoomAction) error {
	c.mu.Lock()
	sessionID := c.sessionID
	focused := c.pages[c.focusedPageID]
	isUser := focused != nil && focused.kind == protocol.WorkspaceUser
	base := c.lastViewport
	curZoom := c.zoomFactor
	c.mu.Unlock()

	if sessionID == "" {
		return errNoFocusedPage
	}
	if !isUser {
		return nil
	}
	if base.Width <= 0 || base.Height <= 0 {
		m, err := c.queryLayoutMetrics(ctx, sessionID)
		if err != nil || m.width <= 0 || m.height <= 0 {
			return err
		}
		base = protocol.ResizeEvent{Width: m.width, Height: m.height, DeviceScaleFactor: 1}
	}

	nextZoom := nextZoomFactor(curZoom, action)
	eff := effectiveViewport(base, nextZoom)
	if err := c.applyViewportToSession(ctx, sessionID, eff); err != nil {
		return err
	}
	c.recordZoom(base, eff, nextZoom)
	return nil
}

func (c *Client) recordZoom(base, eff protocol.ResizeEvent, zoom float64) {
	c.mu.Lock()
	if c.lastViewport.Width <= 0 || c.lastViewport.Height <= 0 {
		c.lastViewport = base
	}
	c.zoomFactor = zoom
	for _, page := range c.pages {
		if page.kind != protocol.WorkspaceUser {
			continue
		}
		page.zoom = zoom
		if page.pageID == c.focusedPageID {
			page.width = eff.Width
			page.height = eff.Height
		}
	}
	c.mu.Unlock()
	c.notifyViewport()
	c.notifyState()
}
