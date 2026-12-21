package chrome

import (
	"cmp"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"github.com/lw396/termcast-browser/internal/protocol"
)

const cdpMetricsTimeout = 750 * time.Millisecond

func (c *Client) FocusedPageID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.focusedPageID
}

func (c *Client) FocusedPage() (protocol.PageSummary, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p, ok := c.pages[c.focusedPageID]
	if !ok {
		return protocol.PageSummary{}, false
	}
	return pageSummaryFromManaged(p), true
}

func (c *Client) focusedSessionID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessionID
}

func (c *Client) requireFocusedSession() (string, error) {
	sessionID := c.focusedSessionID()
	if sessionID == "" {
		return "", errNoFocusedPage
	}
	return sessionID, nil
}

func (c *Client) Navigate(ctx context.Context, targetURL string) error {
	if targetURL == "" {
		return nil
	}
	sessionID, err := c.requireFocusedSession()
	if err != nil {
		return err
	}
	_, err = c.call(ctx, cdpRequest{
		Method:    "Page.navigate",
		SessionID: sessionID,
		Params:    map[string]any{"url": targetURL},
	})
	return err
}

func (c *Client) Back(ctx context.Context) error {
	return c.stepHistory(ctx, -1)
}

func (c *Client) Forward(ctx context.Context) error {
	return c.stepHistory(ctx, 1)
}

func (c *Client) Reload(ctx context.Context) error {
	sessionID, err := c.requireFocusedSession()
	if err != nil {
		return err
	}
	_, err = c.call(ctx, cdpRequest{
		Method:    "Page.reload",
		SessionID: sessionID,
	})
	return err
}

func (c *Client) stepHistory(ctx context.Context, delta int) error {
	sessionID, err := c.requireFocusedSession()
	if err != nil {
		return err
	}

	raw, err := c.call(ctx, cdpRequest{
		Method:    "Page.getNavigationHistory",
		SessionID: sessionID,
	})
	if err != nil {
		return fmt.Errorf("chrome: Page.getNavigationHistory: %w", err)
	}

	var hist cdpNavHistory
	if err := json.Unmarshal(raw, &hist); err != nil {
		return fmt.Errorf("chrome: decode navigation history: %w", err)
	}

	nextIdx := hist.CurrentIndex + delta
	if nextIdx < 0 || nextIdx >= len(hist.Entries) {
		return nil
	}
	_, err = c.call(ctx, cdpRequest{
		Method:    "Page.navigateToHistoryEntry",
		SessionID: sessionID,
		Params:    map[string]any{"entryId": hist.Entries[nextIdx].ID},
	})
	return err
}

func (c *Client) NewTab(ctx context.Context, targetURL string) (string, error) {
	targetURL = cmp.Or(targetURL, aboutBlankURL)
	targetID, err := c.createPageTarget(ctx, aboutBlankURL)
	if err != nil {
		return "", err
	}
	if c.proxy != nil {
		c.proxy.RegisterUserPage(targetID)
	}
	sessionID, err := c.attachAndEnablePage(ctx, targetID)
	if err != nil {
		return "", err
	}

	c.mu.Lock()
	c.upsertPageLocked(cdpTargetInfo{TargetID: targetID, Type: "page", URL: targetURL}, sessionID)
	vp := c.lastViewport
	zoom := c.zoomFactor
	if page, ok := c.pages[targetID]; ok && zoom > 0 {
		page.zoom = zoom
	}
	c.focusedPageID = targetID
	c.sessionID = sessionID
	c.mu.Unlock()

	_, _ = c.call(ctx, cdpRequest{
		Method: "Target.activateTarget",
		Params: map[string]any{"targetId": targetID},
	})
	if vp.Width > 0 && vp.Height > 0 {
		eff := effectiveViewport(vp, zoom)
		if err := c.applyViewportToSession(ctx, sessionID, eff); err == nil {
			c.updatePageMetrics(targetID, eff.Width, eff.Height)
		}
	}
	if targetURL != aboutBlankURL {
		if _, err := c.call(ctx, cdpRequest{
			Method:    "Page.navigate",
			SessionID: sessionID,
			Params:    map[string]any{"url": targetURL},
		}); err != nil {
			return "", err
		}
	}
	c.notifyFocus(sessionID)
	c.notifyState()
	go c.refreshSessionMetadata(sessionID)
	return targetID, nil
}

type selectPageSnapshot struct {
	sessionID string
	kind      protocol.WorkspaceKind
	curW      int
	curH      int
	vp        protocol.ResizeEvent
	zoom      float64
	already   bool
}

func (c *Client) snapshotForSelect(pageID string) (selectPageSnapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	page, ok := c.pages[pageID]
	if !ok {
		return selectPageSnapshot{}, fmt.Errorf("chrome: unknown page %q", pageID)
	}
	if c.focusedPageID == pageID && page.sessionID != "" {
		return selectPageSnapshot{already: true}, nil
	}
	return selectPageSnapshot{
		sessionID: page.sessionID,
		kind:      page.kind,
		curW:      page.width,
		curH:      page.height,
		vp:        c.lastViewport,
		zoom:      c.zoomFactor,
	}, nil
}

func (c *Client) resolveSelectedMetrics(ctx context.Context, sessionID string, snap selectPageSnapshot) pageMetrics {
	metricsCtx, cancel := context.WithTimeout(ctx, cdpMetricsTimeout)
	defer cancel()

	next := pageMetrics{width: snap.curW, height: snap.curH}
	if snap.kind == protocol.WorkspaceUser {
		if snap.vp.Width > 0 && snap.vp.Height > 0 {
			// Re-activating a tab in --headless=new resets RenderWidgetHostView to the
			// browser window size; clearing first prevents EmulationHandler from
			// short-circuiting an identical override.
			if snap.sessionID != "" {
				_, _ = c.call(metricsCtx, cdpRequest{
					Method:    "Emulation.clearDeviceMetricsOverride",
					SessionID: sessionID,
				})
			}
			eff := effectiveViewport(snap.vp, snap.zoom)
			if err := c.applyViewportToSession(metricsCtx, sessionID, eff); err == nil {
				return pageMetrics{width: eff.Width, height: eff.Height}
			}
		}
		return next
	}
	if m, err := c.queryLayoutMetrics(metricsCtx, sessionID); err == nil && m.width > 0 && m.height > 0 {
		return m
	}
	return next
}

func (c *Client) commitSelectedPage(pageID, sessionID string, metrics pageMetrics) {
	c.mu.Lock()
	if p, exists := c.pages[pageID]; exists {
		p.sessionID = sessionID
		if metrics.width > 0 && metrics.height > 0 {
			p.width = metrics.width
			p.height = metrics.height
		}
		if p.kind == protocol.WorkspaceUser && c.zoomFactor > 0 {
			p.zoom = c.zoomFactor
		}
		c.sessionToPage[sessionID] = pageID
		c.focusedPageID = pageID
		c.sessionID = sessionID
	}
	c.mu.Unlock()
}

func (c *Client) SelectPage(ctx context.Context, pageID string) error {
	if pageID == "" {
		return errors.New("chrome: empty page id")
	}
	snap, err := c.snapshotForSelect(pageID)
	if err != nil || snap.already {
		return err
	}

	sessionID := snap.sessionID
	if sessionID == "" {
		sessionID, err = c.attachAndEnablePage(ctx, pageID)
		if err != nil {
			return err
		}
	}

	if _, err := c.call(ctx, cdpRequest{
		Method: "Target.activateTarget",
		Params: map[string]any{"targetId": pageID},
	}); err != nil {
		return fmt.Errorf("chrome: activate target %s: %w", pageID, err)
	}
	metrics := c.resolveSelectedMetrics(ctx, sessionID, snap)

	c.commitSelectedPage(pageID, sessionID, metrics)
	c.notifyFocus(sessionID)
	c.notifyState()
	if snap.kind == protocol.WorkspaceAgent {
		go c.refreshSessionMetadata(sessionID)
	}
	return nil
}

func (c *Client) CloseTab(ctx context.Context, pageID string) error {
	c.mu.Lock()
	if pageID == "" {
		pageID = c.focusedPageID
	}
	if _, ok := c.pages[pageID]; !ok {
		c.mu.Unlock()
		return nil
	}
	isLast := len(c.pageOrder) <= 1
	replacementID := c.pickReplacementLocked(pageID)
	closingFocused := c.focusedPageID == pageID
	c.mu.Unlock()

	// Create a blank replacement before closing the final page so Chromium does not exit.
	if isLast {
		if _, err := c.NewTab(ctx, aboutBlankURL); err != nil {
			return err
		}
	} else if closingFocused && replacementID != "" {
		if err := c.SelectPage(ctx, replacementID); err != nil {
			return err
		}
	}

	if _, err := c.call(ctx, cdpRequest{
		Method: "Target.closeTarget",
		Params: map[string]any{"targetId": pageID},
	}); err != nil {
		return fmt.Errorf("chrome: close target %s: %w", pageID, err)
	}

	c.removePageWithReplacement(pageID)
	if c.proxy != nil {
		c.proxy.UnregisterPage(pageID)
	}
	c.notifyState()
	return nil
}

func (c *Client) attachInitialPage(ctx context.Context) error {
	targets, err := c.discoverOrCreateUserPages(ctx)
	if err != nil {
		return err
	}
	focused := c.chooseInitialFocusTarget(targets)

	sessionID, err := c.attachAndEnablePage(ctx, focused.TargetID)
	if err != nil {
		return err
	}

	c.mu.Lock()
	for _, info := range targets {
		sid := ""
		if info.TargetID == focused.TargetID {
			sid = sessionID
		}
		c.upsertPageLocked(info, sid)
	}
	c.focusedPageID = focused.TargetID
	c.sessionID = sessionID
	c.mu.Unlock()

	if c.proxy != nil {
		for _, info := range targets {
			c.proxy.RegisterUserPage(info.TargetID)
		}
	}

	if _, err := c.call(ctx, cdpRequest{
		Method: "Target.activateTarget",
		Params: map[string]any{"targetId": focused.TargetID},
	}); err != nil {
		return fmt.Errorf("chrome: activate target %s: %w", focused.TargetID, err)
	}
	return nil
}

func (c *Client) chooseInitialFocusTarget(targets []cdpTargetInfo) cdpTargetInfo {
	if c.preferredFocus != "" {
		for _, info := range targets {
			if info.TargetID == c.preferredFocus {
				return info
			}
		}
	}
	for _, info := range targets {
		if info.URL != "" && info.URL != aboutBlankURL {
			return info
		}
	}
	return targets[0]
}

func (c *Client) attachAndEnablePage(ctx context.Context, targetID string) (string, error) {
	raw, err := c.call(ctx, cdpRequest{
		Method: "Target.attachToTarget",
		Params: map[string]any{
			"targetId": targetID,
			"flatten":  true,
		},
	})
	if err != nil {
		return "", fmt.Errorf("chrome: attach target %s: %w", targetID, err)
	}

	var attached struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &attached); err != nil {
		return "", fmt.Errorf("chrome: decode attach response: %w", err)
	}
	if attached.SessionID == "" {
		return "", errors.New("chrome: empty sessionId from Target.attachToTarget")
	}

	if _, err := c.call(ctx, cdpRequest{
		Method:    "Page.enable",
		SessionID: attached.SessionID,
	}); err != nil {
		return "", fmt.Errorf("chrome: Page.enable: %w", err)
	}
	return attached.SessionID, nil
}

func (c *Client) discoverOrCreateUserPages(ctx context.Context) ([]cdpTargetInfo, error) {
	raw, err := c.call(ctx, cdpRequest{Method: "Target.getTargets"})
	if err != nil {
		return nil, fmt.Errorf("chrome: Target.getTargets: %w", err)
	}

	var list struct {
		TargetInfos []cdpTargetInfo `json:"targetInfos"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("chrome: decode Target.getTargets: %w", err)
	}

	var pages []cdpTargetInfo
	for _, info := range list.TargetInfos {
		if info.Type != "page" || info.TargetID == "" || c.isExcludedInitialTarget(info.TargetID) {
			continue
		}
		pages = append(pages, info)
	}
	if len(pages) > 0 {
		return pages, nil
	}

	targetID, err := c.createPageTarget(ctx, aboutBlankURL)
	if err != nil {
		return nil, err
	}
	return []cdpTargetInfo{{TargetID: targetID, Type: "page", URL: aboutBlankURL}}, nil
}

func (c *Client) createPageTarget(ctx context.Context, targetURL string) (string, error) {
	createdRaw, err := c.call(ctx, cdpRequest{
		Method: "Target.createTarget",
		Params: map[string]any{"url": targetURL},
	})
	if err != nil {
		return "", fmt.Errorf("chrome: Target.createTarget: %w", err)
	}
	var created struct {
		TargetID string `json:"targetId"`
	}
	if err := json.Unmarshal(createdRaw, &created); err != nil {
		return "", fmt.Errorf("chrome: decode Target.createTarget: %w", err)
	}
	if created.TargetID == "" {
		return "", errors.New("chrome: empty targetId from Target.createTarget")
	}
	return created.TargetID, nil
}

func (c *Client) isExcludedInitialTarget(targetID string) bool {
	return c.proxy != nil && c.proxy.IsAgentPage(targetID)
}
