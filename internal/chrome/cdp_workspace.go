package chrome

import (
	"cmp"
	"context"
	"slices"

	"github.com/lw396/termcast-browser/internal/protocol"
)

func (c *Client) watchProxyLoop(states <-chan protocol.WorkspaceState, unsub func()) {
	defer unsub()
	for {
		select {
		case <-c.done:
			return
		case state, ok := <-states:
			if !ok {
				return
			}
			c.syncAgentPages(state.AgentPages())
		}
	}
}

func (c *Client) WorkspaceState() protocol.WorkspaceState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.workspaceStateLocked()
}

func (c *Client) workspaceStateLocked() protocol.WorkspaceState {
	pages := make([]protocol.PageSummary, 0, len(c.pageOrder))
	for _, id := range c.pageOrder {
		p, ok := c.pages[id]
		if !ok {
			continue
		}
		pages = append(pages, pageSummaryFromManaged(p))
	}
	return protocol.WorkspaceState{
		FocusedPageID: c.focusedPageID,
		Pages:         pages,
	}
}

func pageSummaryFromManaged(p *managedPage) protocol.PageSummary {
	return protocol.PageSummary{
		PageID:      p.pageID,
		Space:       p.space,
		Kind:        p.kind,
		Title:       p.title,
		URL:         p.url,
		AgentPaused: p.agentPaused,
		Width:       p.width,
		Height:      p.height,
		Zoom:        p.zoom,
	}
}

func (c *Client) upsertPageLocked(info cdpTargetInfo, sessionID string) {
	page, exists := c.pages[info.TargetID]
	if !exists {
		page = &managedPage{
			pageID: info.TargetID,
			space:  protocol.UserSpace,
			kind:   protocol.WorkspaceUser,
		}
		c.pages[info.TargetID] = page
		c.insertUserOrderLocked(info.TargetID)
	}
	if sessionID != "" {
		page.sessionID = sessionID
		c.sessionToPage[sessionID] = info.TargetID
	}
	updateManagedPageMeta(page, info)
}

func (c *Client) insertUserOrderLocked(pageID string) {
	insertAt := len(c.pageOrder)
	for i, id := range c.pageOrder {
		if pg, ok := c.pages[id]; ok && pg.kind == protocol.WorkspaceAgent {
			insertAt = i
			break
		}
	}
	c.pageOrder = slices.Insert(c.pageOrder, insertAt, pageID)
}

func (c *Client) removePageWithReplacement(pageID string) (bool, string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	page, ok := c.pages[pageID]
	if !ok {
		return false, ""
	}
	wasFocused := c.focusedPageID == pageID
	replacementID := ""
	if wasFocused {
		replacementID = c.pickReplacementLocked(pageID)
	}
	delete(c.pages, pageID)
	if page.sessionID != "" {
		delete(c.sessionToPage, page.sessionID)
	}
	if idx := slices.Index(c.pageOrder, pageID); idx >= 0 {
		c.pageOrder = slices.Delete(c.pageOrder, idx, idx+1)
	}
	if wasFocused {
		c.focusedPageID = ""
		c.sessionID = ""
	}
	return true, replacementID
}

func (c *Client) pickReplacementLocked(closingID string) string {
	idx := slices.Index(c.pageOrder, closingID)
	if idx < 0 || len(c.pageOrder) <= 1 {
		return ""
	}
	if idx+1 < len(c.pageOrder) {
		return c.pageOrder[idx+1]
	}
	return c.pageOrder[idx-1]
}

type syncAgentResult struct {
	changed    bool
	refreshIDs []string
	refocusID  string
}

func (c *Client) syncAgentPages(agentPages []protocol.PageSummary) {
	c.mu.Lock()
	res := c.syncAgentPagesLocked(agentPages)
	c.mu.Unlock()

	for _, id := range res.refreshIDs {
		go c.refreshTargetInfo(id)
	}
	if res.refocusID != "" {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), cdpAckTimeout)
			defer cancel()
			_ = c.SelectPage(ctx, res.refocusID)
		}()
	}
	if res.changed {
		c.notifyState()
	}
}

func (c *Client) syncAgentPagesLocked(agentPages []protocol.PageSummary) syncAgentResult {
	var res syncAgentResult
	seen := make(map[string]struct{}, len(agentPages))
	var orderedAgents []string

	for _, ap := range agentPages {
		if ap.PageID == "" || ap.Kind != protocol.WorkspaceAgent {
			continue
		}
		seen[ap.PageID] = struct{}{}
		orderedAgents = append(orderedAgents, ap.PageID)
		c.upsertAgentPageLocked(ap, &res)
	}

	c.pruneMissingAgentPagesLocked(seen, &res)
	nextOrder := c.rebuildOrderLocked(orderedAgents)
	if !slices.Equal(c.pageOrder, nextOrder) {
		c.pageOrder = nextOrder
		res.changed = true
	}
	if c.focusedPageID == "" && len(c.pageOrder) > 0 {
		res.refocusID = c.pageOrder[0]
	}
	return res
}

func (c *Client) upsertAgentPageLocked(ap protocol.PageSummary, res *syncAgentResult) {
	if existing, ok := c.pages[ap.PageID]; ok {
		if existing.kind == protocol.WorkspaceUser {
			return
		}
		if mergeAgentSummary(existing, ap) {
			res.changed = true
		}
		return
	}
	c.pages[ap.PageID] = &managedPage{
		pageID:      ap.PageID,
		space:       cmp.Or(ap.Space, protocol.DefaultAgentSpace),
		kind:        protocol.WorkspaceAgent,
		title:       ap.Title,
		url:         ap.URL,
		agentPaused: ap.AgentPaused,
	}
	res.changed = true
	if ap.Title == "" || ap.URL == "" {
		res.refreshIDs = append(res.refreshIDs, ap.PageID)
	}
}

func (c *Client) pruneMissingAgentPagesLocked(seen map[string]struct{}, res *syncAgentResult) {
	for id, pg := range c.pages {
		if pg.kind != protocol.WorkspaceAgent {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		delete(c.pages, id)
		if pg.sessionID != "" {
			delete(c.sessionToPage, pg.sessionID)
		}
		if c.focusedPageID == id {
			c.focusedPageID = ""
			c.sessionID = ""
		}
		res.changed = true
	}
}

func mergeAgentSummary(dst *managedPage, src protocol.PageSummary) bool {
	changed := false
	space := cmp.Or(src.Space, protocol.DefaultAgentSpace)
	if dst.space != space {
		dst.space = space
		changed = true
	}
	if dst.agentPaused != src.AgentPaused {
		dst.agentPaused = src.AgentPaused
		changed = true
	}
	if dst.title == "" && src.Title != "" {
		dst.title = src.Title
		changed = true
	}
	if dst.url == "" && src.URL != "" {
		dst.url = src.URL
		changed = true
	}
	return changed
}

func (c *Client) rebuildOrderLocked(orderedAgents []string) []string {
	out := make([]string, 0, len(c.pages))
	for _, id := range c.pageOrder {
		if pg, ok := c.pages[id]; ok && pg.kind == protocol.WorkspaceUser {
			out = append(out, id)
		}
	}
	for _, id := range orderedAgents {
		if pg, ok := c.pages[id]; ok && pg.kind == protocol.WorkspaceAgent {
			out = append(out, id)
		}
	}
	return out
}
