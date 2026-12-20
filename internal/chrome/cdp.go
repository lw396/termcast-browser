package chrome

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/lw396/termcast-browser/internal/protocol"
)

const (
	cdpReadLimit     = 64 << 20
	cdpAckTimeout    = 2 * time.Second
	cdpShutdownGrace = 1 * time.Second
)

var ErrClientClosed = errors.New("chrome: client closed")

type cdpRequest struct {
	ID        int64  `json:"id"`
	Method    string `json:"method"`
	SessionID string `json:"sessionId,omitempty"`
	Params    any    `json:"params,omitempty"`
}

type cdpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *cdpError) Error() string {
	return fmt.Sprintf("cdp error %d: %s", e.Code, e.Message)
}

type cdpMessage struct {
	ID        int64          `json:"id,omitzero"`
	Method    string         `json:"method,omitempty"`
	SessionID string         `json:"sessionId,omitempty"`
	Params    jsontext.Value `json:"params,omitempty"`
	Result    jsontext.Value `json:"result,omitempty"`
	Error     *cdpError      `json:"error,omitzero"`
}

type cdpResponse struct {
	result jsontext.Value
	err    error
}

type cdpEvent struct {
	method    string
	sessionID string
	params    jsontext.Value
}

type eventSubscription struct {
	id      int64
	method  string
	handler func(cdpEvent)
}

type managedPage struct {
	pageID      string
	sessionID   string
	space       string
	kind        protocol.WorkspaceKind
	title       string
	url         string
	agentPaused bool
	width       int
	height      int
}

type cdpTargetInfo struct {
	TargetID string `json:"targetId"`
	Type     string `json:"type"`
	Title    string `json:"title"`
	URL      string `json:"url"`
	OpenerID string `json:"openerId"`
}

type Client struct {
	cdpAddr string

	nextID atomic.Int64

	writeMu sync.Mutex
	mu      sync.Mutex
	conn    *websocket.Conn
	pending map[int64]chan cdpResponse
	subs    []eventSubscription

	focusedPageID        string
	sessionID            string
	pages                map[string]*managedPage
	pageOrder            []string
	sessionToPage        map[string]string
	lastViewport          protocol.ResizeEvent
	excludeInitialTarget  func(string) bool
	preferredInitialFocus string
	stateWatchers         map[int64]chan protocol.WorkspaceState
	focusWatchers         map[int64]chan string
	viewportWatchers      map[int64]chan struct{}

	done      chan struct{}
	readDone  chan struct{}
	closeOnce sync.Once
}

func NewClient(cdpAddr string) *Client {
	return &Client{
		cdpAddr:       cdpAddr,
		pending:       make(map[int64]chan cdpResponse),
		pages:         make(map[string]*managedPage),
		sessionToPage: make(map[string]string),
		stateWatchers:    make(map[int64]chan protocol.WorkspaceState),
		focusWatchers:    make(map[int64]chan string),
		viewportWatchers: make(map[int64]chan struct{}),
		done:          make(chan struct{}),
	}
}

func (c *Client) Connect(ctx context.Context) error {
	ep, err := resolveExternalCDP(ctx, c.cdpAddr)
	if err != nil {
		return err
	}

	conn, _, err := websocket.Dial(ctx, ep.wsURL, nil)
	if err != nil {
		return fmt.Errorf("chrome: dial cdp %s: %w", ep.wsURL, err)
	}
	conn.SetReadLimit(cdpReadLimit)

	c.mu.Lock()
	c.conn = conn
	c.readDone = make(chan struct{})
	c.mu.Unlock()

	go c.readLoop(conn)
	c.registerLifecycleSubscriptions()

	if err := c.attachInitialPage(ctx); err != nil {
		_ = c.Close()
		return err
	}
	_, _ = c.call(ctx, cdpRequest{
		Method: "Target.setDiscoverTargets",
		Params: map[string]any{"discover": true},
	})
	return nil
}

func (c *Client) SetExcludeInitialTarget(fn func(string) bool) {
	c.mu.Lock()
	c.excludeInitialTarget = fn
	c.mu.Unlock()
}

func (c *Client) SetPreferredInitialFocus(pageID string) {
	c.mu.Lock()
	c.preferredInitialFocus = pageID
	c.mu.Unlock()
}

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

func (c *Client) SyncAgentPages(agentPages []protocol.PageSummary) {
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

func (c *Client) WorkspaceState() protocol.WorkspaceState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.workspaceStateLocked()
}

func (c *Client) WatchState() (<-chan protocol.WorkspaceState, func()) {
	id := c.nextID.Add(1)
	ch := make(chan protocol.WorkspaceState, 1)

	c.mu.Lock()
	c.stateWatchers[id] = ch
	c.mu.Unlock()

	return ch, func() {
		c.mu.Lock()
		delete(c.stateWatchers, id)
		c.mu.Unlock()
	}
}

func (c *Client) Done() <-chan struct{} {
	return c.done
}

func (c *Client) Navigate(ctx context.Context, targetURL string) error {
	if targetURL == "" {
		return nil
	}
	sessionID := c.focusedSessionID()
	if sessionID == "" {
		return errors.New("chrome: no focused page attached")
	}
	_, err := c.call(ctx, cdpRequest{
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
	sessionID := c.focusedSessionID()
	if sessionID == "" {
		return errors.New("chrome: no focused page attached")
	}
	_, err := c.call(ctx, cdpRequest{
		Method:    "Page.reload",
		SessionID: sessionID,
	})
	return err
}

func (c *Client) NewTab(ctx context.Context, targetURL string) (string, error) {
	targetURL = cmp.Or(targetURL, "about:blank")
	targetID, err := c.createPageTarget(ctx, "about:blank")
	if err != nil {
		return "", err
	}
	sessionID, err := c.attachAndEnablePage(ctx, targetID)
	if err != nil {
		return "", err
	}

	c.mu.Lock()
	c.upsertPageLocked(cdpTargetInfo{TargetID: targetID, Type: "page", URL: targetURL}, sessionID)
	vp := c.lastViewport
	c.focusedPageID = targetID
	c.sessionID = sessionID
	c.mu.Unlock()

	_, _ = c.call(ctx, cdpRequest{
		Method: "Target.activateTarget",
		Params: map[string]any{"targetId": targetID},
	})
	if vp.Width > 0 && vp.Height > 0 {
		if err := c.applyViewportToSession(ctx, sessionID, vp); err == nil {
			c.setPageMetrics(targetID, vp.Width, vp.Height)
		}
	}
	if targetURL != "about:blank" {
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
	}, nil
}

func (c *Client) resolveSelectedMetrics(ctx context.Context, sessionID string, snap selectPageSnapshot) pageMetrics {
	next := pageMetrics{width: snap.curW, height: snap.curH}
	if snap.kind == protocol.WorkspaceUser {
		if snap.vp.Width > 0 && snap.vp.Height > 0 {
			// Re-activating a tab in --headless=new resets RenderWidgetHostView to the
			// browser window size; clearing first prevents EmulationHandler from
			// short-circuiting an identical override.
			if snap.sessionID != "" {
				_, _ = c.call(ctx, cdpRequest{
					Method:    "Emulation.clearDeviceMetricsOverride",
					SessionID: sessionID,
				})
			}
			if err := c.applyViewportToSession(ctx, sessionID, snap.vp); err == nil {
				return pageMetrics{width: snap.vp.Width, height: snap.vp.Height}
			}
		}
		return next
	}
	if m, err := c.queryLayoutMetrics(ctx, sessionID); err == nil && m.width > 0 && m.height > 0 {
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
		if _, err := c.NewTab(ctx, "about:blank"); err != nil {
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

	c.removePage(pageID)
	c.notifyState()
	return nil
}

func (c *Client) CaptureScreenshot(ctx context.Context) (CapturedFrame, error) {
	sessionID := c.focusedSessionID()
	if sessionID == "" {
		return CapturedFrame{}, errors.New("chrome: no focused page attached")
	}
	return c.captureScreenshotForSession(ctx, sessionID)
}

func (c *Client) captureScreenshotForSession(ctx context.Context, sessionID string) (CapturedFrame, error) {
	raw, err := c.call(ctx, cdpRequest{
		Method:    "Page.captureScreenshot",
		SessionID: sessionID,
		Params:    map[string]any{"format": "png"},
	})
	if err != nil {
		return CapturedFrame{}, err
	}

	var result struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return CapturedFrame{}, fmt.Errorf("chrome: decode screenshot response: %w", err)
	}
	return decodeBase64Frame(result.Data, time.Duration(time.Now().UnixNano()))
}

func (c *Client) Close() error {
	var closeErr error
	var readDone chan struct{}
	c.closeOnce.Do(func() {
		close(c.done)

		c.mu.Lock()
		conn := c.conn
		readDone = c.readDone
		pending := c.pending
		c.pending = make(map[int64]chan cdpResponse)
		c.subs = nil
		c.mu.Unlock()

		for _, ch := range pending {
			ch <- cdpResponse{err: ErrClientClosed}
		}
		if conn != nil {
			closeErr = conn.CloseNow()
		}
	})
	if readDone != nil {
		<-readDone
	}
	return closeErr
}

func (c *Client) focusedSessionID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessionID
}

func (c *Client) watchFocus() (<-chan string, func()) {
	id := c.nextID.Add(1)
	ch := make(chan string, 1)

	c.mu.Lock()
	c.focusWatchers[id] = ch
	c.mu.Unlock()

	return ch, func() {
		c.mu.Lock()
		delete(c.focusWatchers, id)
		c.mu.Unlock()
	}
}

func (c *Client) watchViewport() (<-chan struct{}, func()) {
	id := c.nextID.Add(1)
	ch := make(chan struct{}, 1)

	c.mu.Lock()
	c.viewportWatchers[id] = ch
	c.mu.Unlock()

	return ch, func() {
		c.mu.Lock()
		delete(c.viewportWatchers, id)
		c.mu.Unlock()
	}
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

func (c *Client) expectedUserViewport(sessionID string) (int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lastViewport.Width <= 0 || c.lastViewport.Height <= 0 {
		return 0, 0
	}
	pageID := c.sessionToPage[sessionID]
	page := c.pages[pageID]
	if page == nil || page.kind != protocol.WorkspaceUser {
		return 0, 0
	}
	return c.lastViewport.Width, c.lastViewport.Height
}

func (c *Client) recordViewport(evt protocol.ResizeEvent) {
	c.mu.Lock()
	c.lastViewport = evt
	if page, ok := c.pages[c.focusedPageID]; ok {
		page.width = evt.Width
		page.height = evt.Height
	}
	c.mu.Unlock()
	c.notifyViewport()
}

func (c *Client) stepHistory(ctx context.Context, delta int) error {
	sessionID := c.focusedSessionID()
	if sessionID == "" {
		return errors.New("chrome: no focused page attached")
	}

	raw, err := c.call(ctx, cdpRequest{
		Method:    "Page.getNavigationHistory",
		SessionID: sessionID,
	})
	if err != nil {
		return fmt.Errorf("chrome: Page.getNavigationHistory: %w", err)
	}

	var hist struct {
		CurrentIndex int `json:"currentIndex"`
		Entries      []struct {
			ID int `json:"id"`
		} `json:"entries"`
	}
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
	var payload struct {
		TargetInfo cdpTargetInfo `json:"targetInfo"`
	}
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
	c.mu.Unlock()
	c.notifyState()
}

func (c *Client) handleTargetInfoChanged(evt cdpEvent) {
	var payload struct {
		TargetInfo cdpTargetInfo `json:"targetInfo"`
	}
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

	var hist struct {
		CurrentIndex int `json:"currentIndex"`
		Entries      []struct {
			Title string `json:"title"`
			URL   string `json:"url"`
		} `json:"entries"`
	}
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

	if _, err := c.call(ctx, cdpRequest{
		Method: "Target.activateTarget",
		Params: map[string]any{"targetId": focused.TargetID},
	}); err != nil {
		return fmt.Errorf("chrome: activate target %s: %w", focused.TargetID, err)
	}
	return nil
}

func (c *Client) chooseInitialFocusTarget(targets []cdpTargetInfo) cdpTargetInfo {
	c.mu.Lock()
	preferred := c.preferredInitialFocus
	c.mu.Unlock()

	if preferred != "" {
		for _, info := range targets {
			if info.TargetID == preferred {
				return info
			}
		}
	}
	for _, info := range targets {
		if info.URL != "" && info.URL != "about:blank" {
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

	targetID, err := c.createPageTarget(ctx, "about:blank")
	if err != nil {
		return nil, err
	}
	return []cdpTargetInfo{{TargetID: targetID, Type: "page", URL: "about:blank"}}, nil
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

func (c *Client) upsertPageLocked(info cdpTargetInfo, sessionID string) {
	page, exists := c.pages[info.TargetID]
	if !exists {
		page = &managedPage{
			pageID: info.TargetID,
			space:  "user",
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

func (c *Client) removePage(pageID string) bool {
	removed, _ := c.removePageWithReplacement(pageID)
	return removed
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
	}
}

type syncAgentResult struct {
	changed    bool
	refreshIDs []string
	refocusID  string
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
		space:       cmp.Or(ap.Space, defaultAgentSpace),
		kind:        protocol.WorkspaceAgent,
		title:       ap.Title,
		url:         ap.URL,
		agentPaused: ap.AgentPaused,
		width:       ap.Width,
		height:      ap.Height,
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
	space := cmp.Or(src.Space, defaultAgentSpace)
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
	if dst.width == 0 && src.Width > 0 {
		dst.width = src.Width
		changed = true
	}
	if dst.height == 0 && src.Height > 0 {
		dst.height = src.Height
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

func (c *Client) isExcludedInitialTarget(targetID string) bool {
	c.mu.Lock()
	fn := c.excludeInitialTarget
	pg := c.pages[targetID]
	c.mu.Unlock()
	if pg != nil && pg.kind == protocol.WorkspaceAgent {
		return true
	}
	return fn != nil && fn(targetID)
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

func (c *Client) setPageMetrics(pageID string, width, height int) {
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
	if sessionID == "" || width <= 0 || height <= 0 {
		return
	}
	c.mu.Lock()
	pageID := c.sessionToPage[sessionID]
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
	var payload struct {
		TargetInfo cdpTargetInfo `json:"targetInfo"`
	}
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

func (c *Client) subscribe(method string, handler func(cdpEvent)) func() {
	subID := c.nextID.Add(1)
	c.mu.Lock()
	c.subs = append(c.subs, eventSubscription{
		id:      subID,
		method:  method,
		handler: handler,
	})
	c.mu.Unlock()

	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		for i, sub := range c.subs {
			if sub.id == subID {
				c.subs = append(c.subs[:i], c.subs[i+1:]...)
				return
			}
		}
	}
}

func (c *Client) call(ctx context.Context, req cdpRequest) (jsontext.Value, error) {
	req.ID = c.nextID.Add(1)
	ch := make(chan cdpResponse, 1)

	c.mu.Lock()
	select {
	case <-c.done:
		c.mu.Unlock()
		return nil, ErrClientClosed
	default:
	}
	c.pending[req.ID] = ch
	conn := c.conn
	c.mu.Unlock()

	if err := c.writeMessage(ctx, conn, req); err != nil {
		c.removePending(req.ID)
		return nil, err
	}

	select {
	case resp := <-ch:
		return resp.result, resp.err
	case <-ctx.Done():
		c.removePending(req.ID)
		return nil, ctx.Err()
	case <-c.done:
		return nil, ErrClientClosed
	}
}

func (c *Client) sendAsync(ctx context.Context, req cdpRequest) error {
	req.ID = c.nextID.Add(1)
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil {
		return ErrClientClosed
	}
	return c.writeMessage(ctx, conn, req)
}

func (c *Client) writeMessage(ctx context.Context, conn *websocket.Conn, req cdpRequest) error {
	if conn == nil {
		return ErrClientClosed
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("chrome: marshal cdp request %s: %w", req.Method, err)
	}

	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return conn.Write(ctx, websocket.MessageText, payload)
}

func (c *Client) removePending(id int64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

func (c *Client) readLoop(conn *websocket.Conn) {
	defer close(c.readDone)
	defer func() {
		c.closeOnce.Do(func() {
			close(c.done)
			c.failPending(ErrClientClosed)
		})
	}()

	for {
		_, data, err := conn.Read(context.Background())
		if err != nil {
			return
		}
		var msg cdpMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		c.dispatchMessage(msg)
	}
}

func (c *Client) dispatchMessage(msg cdpMessage) {
	if msg.ID != 0 {
		c.mu.Lock()
		ch := c.pending[msg.ID]
		delete(c.pending, msg.ID)
		c.mu.Unlock()
		if ch != nil {
			var err error
			if msg.Error != nil {
				err = msg.Error
			}
			ch <- cdpResponse{result: msg.Result, err: err}
		}
		return
	}

	if msg.Method == "" {
		return
	}
	c.mu.Lock()
	var handlers []func(cdpEvent)
	for _, sub := range c.subs {
		if sub.method == msg.Method {
			handlers = append(handlers, sub.handler)
		}
	}
	c.mu.Unlock()

	evt := cdpEvent{
		method:    msg.Method,
		sessionID: msg.SessionID,
		params:    msg.Params,
	}
	for _, h := range handlers {
		h(evt)
	}
}

func (c *Client) failPending(err error) {
	c.mu.Lock()
	pending := c.pending
	c.pending = make(map[int64]chan cdpResponse)
	c.mu.Unlock()
	for _, ch := range pending {
		ch <- cdpResponse{err: err}
	}
}
