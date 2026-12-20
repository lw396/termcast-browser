package chrome

import (
	"context"
	json "encoding/json/v2"
	"math"

	"github.com/lw396/termcast-browser/internal/protocol"
)

func (c *Client) registerLifecycleSubscriptions() {
	c.subscribe("Target.targetCreated", c.handleTargetCreated)
	c.subscribe("Target.targetInfoChanged", c.handleTargetInfoChanged)
	c.subscribe("Target.targetDestroyed", c.handleTargetDestroyed)
	c.subscribe("Page.frameNavigated", c.handleFrameNavigated)
	c.subscribe("Page.navigatedWithinDocument", c.handleNavigatedWithinDocument)
	c.subscribe("Page.loadEventFired", c.handlePageLoaded)
	c.subscribe("Page.frameStoppedLoading", c.handlePageLoaded)
}

func (c *Client) handleTargetCreated(evt cdpEvent) {
	var payload cdpTargetInfoPayload
	if err := json.Unmarshal(evt.params, &payload); err != nil {
		return
	}
	info := payload.TargetInfo
	if info.Type != "page" || info.TargetID == "" {
		return
	}

	c.mu.Lock()
	if _, exists := c.pages[info.TargetID]; exists {
		changed := updateManagedPageMeta(c.pages[info.TargetID], info)
		c.mu.Unlock()
		if changed {
			c.notifyState()
		}
		return
	}
	if info.OpenerID == "" {
		c.mu.Unlock()
		return
	}
	opener, ok := c.pages[info.OpenerID]
	if !ok || opener.kind != protocol.WorkspaceUser {
		c.mu.Unlock()
		return
	}
	c.upsertPageLocked(info, "")
	shouldFocus := c.focusedPageID == info.OpenerID
	c.mu.Unlock()
	if c.proxy != nil {
		c.proxy.RegisterUserPage(info.TargetID)
	}
	c.notifyState()
	if shouldFocus {
		go func(targetID string) {
			ctx, cancel := context.WithTimeout(context.Background(), cdpAckTimeout)
			defer cancel()
			_ = c.SelectPage(ctx, targetID)
		}(info.TargetID)
	}
}

func (c *Client) handleTargetInfoChanged(evt cdpEvent) {
	var payload cdpTargetInfoPayload
	if err := json.Unmarshal(evt.params, &payload); err != nil {
		return
	}
	info := payload.TargetInfo
	if info.TargetID == "" {
		return
	}

	c.mu.Lock()
	page, exists := c.pages[info.TargetID]
	if !exists {
		c.mu.Unlock()
		return
	}
	changed := updateManagedPageMeta(page, info)
	c.mu.Unlock()
	if changed {
		c.notifyState()
	}
}

func (c *Client) handleTargetDestroyed(evt cdpEvent) {
	var payload struct {
		TargetID string `json:"targetId"`
	}
	if err := json.Unmarshal(evt.params, &payload); err != nil || payload.TargetID == "" {
		return
	}
	removed, replacementID := c.removePageWithReplacement(payload.TargetID)
	if !removed {
		return
	}
	if c.proxy != nil {
		c.proxy.UnregisterPage(payload.TargetID)
	}
	if replacementID != "" {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), cdpAckTimeout)
			defer cancel()
			_ = c.SelectPage(ctx, replacementID)
		}()
	}
	c.notifyState()
}

func (c *Client) handleFrameNavigated(evt cdpEvent) {
	var payload struct {
		Frame struct {
			ParentID string `json:"parentId"`
			URL      string `json:"url"`
		} `json:"frame"`
	}
	if err := json.Unmarshal(evt.params, &payload); err != nil {
		return
	}
	if payload.Frame.ParentID != "" || payload.Frame.URL == "" {
		return
	}
	c.updateSessionURL(evt.sessionID, payload.Frame.URL)
}

func (c *Client) handleNavigatedWithinDocument(evt cdpEvent) {
	var payload struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(evt.params, &payload); err != nil || payload.URL == "" {
		return
	}
	c.updateSessionURL(evt.sessionID, payload.URL)
	go c.refreshSessionMetadata(evt.sessionID)
}

func (c *Client) handlePageLoaded(evt cdpEvent) {
	if evt.sessionID == "" {
		return
	}
	go c.refreshSessionMetadata(evt.sessionID)
}

func (c *Client) refreshSessionMetadata(sessionID string) {
	ctx, cancel := context.WithTimeout(context.Background(), cdpAckTimeout)
	defer cancel()

	raw, err := c.call(ctx, cdpRequest{
		Method:    "Page.getNavigationHistory",
		SessionID: sessionID,
	})
	if err != nil {
		return
	}

	var hist cdpNavHistory
	if err := json.Unmarshal(raw, &hist); err != nil {
		return
	}
	if hist.CurrentIndex < 0 || hist.CurrentIndex >= len(hist.Entries) {
		return
	}
	entry := hist.Entries[hist.CurrentIndex]

	c.mu.Lock()
	pageID := c.sessionToPage[sessionID]
	page := c.pages[pageID]
	changed := false
	if page != nil {
		if entry.Title != "" && page.title != entry.Title {
			page.title = entry.Title
			changed = true
		}
		if entry.URL != "" && page.url != entry.URL {
			page.url = entry.URL
			changed = true
		}
	}
	c.mu.Unlock()
	if changed {
		c.notifyState()
	}
}

func (c *Client) refreshTargetInfo(targetID string) {
	ctx, cancel := context.WithTimeout(context.Background(), cdpAckTimeout)
	defer cancel()

	raw, err := c.call(ctx, cdpRequest{
		Method: "Target.getTargetInfo",
		Params: map[string]any{"targetId": targetID},
	})
	if err != nil {
		return
	}
	var payload cdpTargetInfoPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return
	}
	c.mu.Lock()
	page, ok := c.pages[targetID]
	changed := ok && updateManagedPageMeta(page, payload.TargetInfo)
	c.mu.Unlock()
	if changed {
		c.notifyState()
	}
}

func (c *Client) updateSessionURL(sessionID, nextURL string) {
	if sessionID == "" || nextURL == "" {
		return
	}
	c.mu.Lock()
	pageID := c.sessionToPage[sessionID]
	page := c.pages[pageID]
	changed := false
	if page != nil && page.url != nextURL {
		page.url = nextURL
		changed = true
	}
	c.mu.Unlock()
	if changed {
		c.notifyState()
	}
}

func updateManagedPageMeta(page *managedPage, info cdpTargetInfo) bool {
	changed := false
	if info.Title != "" && page.title != info.Title {
		page.title = info.Title
		changed = true
	}
	if info.URL != "" && page.url != info.URL {
		page.url = info.URL
		changed = true
	}
	return changed
}

type pageMetrics struct {
	width  int
	height int
}

func (c *Client) queryLayoutMetrics(ctx context.Context, sessionID string) (pageMetrics, error) {
	raw, err := c.call(ctx, cdpRequest{
		Method:    "Page.getLayoutMetrics",
		SessionID: sessionID,
	})
	if err != nil {
		return pageMetrics{}, err
	}
	var metrics struct {
		CSSVisualViewport struct {
			ClientWidth  float64 `json:"clientWidth"`
			ClientHeight float64 `json:"clientHeight"`
		} `json:"cssVisualViewport"`
		CSSLayoutViewport struct {
			ClientWidth  float64 `json:"clientWidth"`
			ClientHeight float64 `json:"clientHeight"`
		} `json:"cssLayoutViewport"`
		VisualViewport struct {
			ClientWidth  float64 `json:"clientWidth"`
			ClientHeight float64 `json:"clientHeight"`
		} `json:"visualViewport"`
		LayoutViewport struct {
			ClientWidth  float64 `json:"clientWidth"`
			ClientHeight float64 `json:"clientHeight"`
		} `json:"layoutViewport"`
	}
	if err := json.Unmarshal(raw, &metrics); err != nil {
		return pageMetrics{}, err
	}
	for _, vp := range [][2]float64{
		{metrics.CSSLayoutViewport.ClientWidth, metrics.CSSLayoutViewport.ClientHeight},
		{metrics.CSSVisualViewport.ClientWidth, metrics.CSSVisualViewport.ClientHeight},
		{metrics.LayoutViewport.ClientWidth, metrics.LayoutViewport.ClientHeight},
		{metrics.VisualViewport.ClientWidth, metrics.VisualViewport.ClientHeight},
	} {
		w := int(math.Round(vp[0]))
		h := int(math.Round(vp[1]))
		if w > 0 && h > 0 {
			return pageMetrics{width: w, height: h}, nil
		}
	}
	return pageMetrics{}, nil
}

func (c *Client) updatePageMetrics(pageID string, width, height int) {
	if pageID == "" || width <= 0 || height <= 0 {
		return
	}
	c.mu.Lock()
	changed := false
	if p, ok := c.pages[pageID]; ok && (p.width != width || p.height != height) {
		p.width = width
		p.height = height
		changed = true
	}
	c.mu.Unlock()
	if changed {
		c.notifyState()
	}
}

func (c *Client) updateSessionMetrics(sessionID string, width, height int) {
	if sessionID == "" {
		return
	}
	c.mu.Lock()
	pageID := c.sessionToPage[sessionID]
	c.mu.Unlock()
	c.updatePageMetrics(pageID, width, height)
}

type expectedViewport struct {
	css  pageMetrics
	phys pageMetrics
}

func (c *Client) expectedUserViewport(sessionID string) expectedViewport {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lastViewport.Width <= 0 || c.lastViewport.Height <= 0 {
		return expectedViewport{}
	}
	pageID := c.sessionToPage[sessionID]
	page := c.pages[pageID]
	if page == nil || page.kind != protocol.WorkspaceUser {
		return expectedViewport{}
	}
	eff := effectiveViewport(c.lastViewport, c.zoomFactor)
	return expectedViewport{
		css:  pageMetrics{width: eff.Width, height: eff.Height},
		phys: physicalViewportSize(eff),
	}
}

func (c *Client) recordViewport(base, eff protocol.ResizeEvent) {
	c.mu.Lock()
	c.lastViewport = base
	if page, ok := c.pages[c.focusedPageID]; ok {
		page.width = eff.Width
		page.height = eff.Height
	}
	c.mu.Unlock()
	c.notifyViewport()
	c.notifyState()
}

func (c *Client) notifyViewport() {
	c.mu.Lock()
	watchers := make([]chan struct{}, 0, len(c.viewportWatchers))
	for _, ch := range c.viewportWatchers {
		watchers = append(watchers, ch)
	}
	c.mu.Unlock()

	for _, ch := range watchers {
		publishLatest(ch, struct{}{})
	}
}

func (c *Client) notifyState() {
	c.mu.Lock()
	snap := c.workspaceStateLocked()
	watchers := make([]chan protocol.WorkspaceState, 0, len(c.stateWatchers))
	for _, ch := range c.stateWatchers {
		watchers = append(watchers, ch)
	}
	c.mu.Unlock()

	for _, ch := range watchers {
		publishLatest(ch, snap)
	}
}

func (c *Client) notifyFocus(sessionID string) {
	if sessionID == "" {
		return
	}
	c.mu.Lock()
	watchers := make([]chan string, 0, len(c.focusWatchers))
	for _, ch := range c.focusWatchers {
		watchers = append(watchers, ch)
	}
	c.mu.Unlock()

	for _, ch := range watchers {
		publishLatest(ch, sessionID)
	}
}

func publishLatest[T any](ch chan T, val T) {
	select {
	case ch <- val:
		return
	default:
	}
	select {
	case <-ch:
	default:
	}
	select {
	case ch <- val:
	default:
	}
}
