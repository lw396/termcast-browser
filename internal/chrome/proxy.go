package chrome

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lw396/termcast-browser/internal/protocol"
)

const (
	DefaultProxyListenAddr = "127.0.0.1:9222"
	proxyShutdownTimeout   = 2 * time.Second
	proxyHTTPBodyLimit     = 8 << 20
	cdpServerErrorCode     = -32000
	internalCDPReqIDBase   = 1 << 29
	maxDestroyedTombstones = 4096
	errNoSuchTargetID      = "No such target id"
	errNoTargetFound       = "No target with given id found"
)

type ProxyConfig struct {
	ListenAddr   string
	UpstreamAddr string
	DefaultSpace string
}

type trackedPage struct {
	pageID string
	space  string
	kind   protocol.WorkspaceKind
	title  string
	url    string
	order  int64
}

type targetMeta struct {
	targetID string
	title    string
	url      string
}

type targetOwner struct {
	kind  protocol.WorkspaceKind
	space string
}

type Proxy struct {
	listenAddr   string
	defaultSpace string
	httpClient   *http.Client

	ready     chan struct{}
	readyOnce sync.Once
	closeOnce sync.Once

	mu              sync.RWMutex
	upstreamHost    string
	boundAddr       string
	server          *http.Server
	listener        net.Listener
	nextOrder       int64
	pages           map[string]*trackedPage
	hiddenTargets   map[string]struct{}
	destroyedOwners map[string]targetOwner
	destroyedOrder  []string
	pausedSpaces    map[string]bool
	nextWatchID     atomic.Int64
	stateWatchers   map[int64]chan protocol.WorkspaceState
}

func NewProxy(cfg ProxyConfig) *Proxy {
	defaultSpace := cmp.Or(strings.TrimSpace(cfg.DefaultSpace), protocol.DefaultAgentSpace)
	return &Proxy{
		listenAddr:      cmp.Or(cfg.ListenAddr, DefaultProxyListenAddr),
		defaultSpace:    defaultSpace,
		httpClient:      &http.Client{Timeout: cdpHTTPTimeout},
		ready:           make(chan struct{}),
		upstreamHost:    normalizeUpstreamHost(cfg.UpstreamAddr),
		pages:           make(map[string]*trackedPage),
		hiddenTargets:   make(map[string]struct{}),
		destroyedOwners: make(map[string]targetOwner),
		pausedSpaces:    make(map[string]bool),
		stateWatchers:   make(map[int64]chan protocol.WorkspaceState),
	}
}

func (p *Proxy) Ready() <-chan struct{} {
	return p.ready
}

func (p *Proxy) Addr() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return cmp.Or(p.boundAddr, p.listenAddr)
}

func (p *Proxy) SetUpstream(addr string) {
	host := normalizeUpstreamHost(addr)
	p.mu.Lock()
	changed := p.upstreamHost != "" && host != "" && p.upstreamHost != host
	p.upstreamHost = host
	if changed {
		clear(p.pages)
		clear(p.hiddenTargets)
		clear(p.destroyedOwners)
		p.destroyedOrder = nil
	}
	p.mu.Unlock()
	if changed {
		p.notifyState()
	}
}

func (p *Proxy) RegisterUserPage(targetID string) {
	if targetID == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.destroyedOwners, targetID)
	if existing, ok := p.pages[targetID]; ok {
		if existing.kind == protocol.WorkspaceAgent {
			return
		}
		existing.space = protocol.UserSpace
		existing.kind = protocol.WorkspaceUser
		return
	}
	p.nextOrder++
	p.pages[targetID] = &trackedPage{
		pageID: targetID,
		space:  protocol.UserSpace,
		kind:   protocol.WorkspaceUser,
		order:  p.nextOrder,
	}
}

func (p *Proxy) RegisterAgentPage(space string, page protocol.PageSummary) {
	resolved := cmp.Or(strings.TrimSpace(space), page.Space, p.defaultSpace)
	p.registerAgentPage(resolved, targetMeta{
		targetID: page.PageID,
		title:    page.Title,
		url:      page.URL,
	})
}

func (p *Proxy) IsAgentPage(targetID string) bool {
	if targetID == "" {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	pg, ok := p.pages[targetID]
	return ok && pg.kind == protocol.WorkspaceAgent
}

func (p *Proxy) agentPages() []protocol.PageSummary {
	p.mu.RLock()
	defer p.mu.RUnlock()
	var tracked []*trackedPage
	for _, pg := range p.pages {
		if pg.kind == protocol.WorkspaceAgent {
			tracked = append(tracked, pg)
		}
	}
	slices.SortFunc(tracked, compareTrackedPages)
	out := make([]protocol.PageSummary, 0, len(tracked))
	for _, pg := range tracked {
		out = append(out, p.summaryLocked(pg))
	}
	return out
}

func (p *Proxy) WatchState() (<-chan protocol.WorkspaceState, func()) {
	id := p.nextWatchID.Add(1)
	ch := make(chan protocol.WorkspaceState, 1)

	p.mu.Lock()
	p.stateWatchers[id] = ch
	p.mu.Unlock()

	return ch, func() {
		p.mu.Lock()
		delete(p.stateWatchers, id)
		p.mu.Unlock()
	}
}

func (p *Proxy) UnregisterPage(targetID string) {
	if targetID == "" {
		return
	}
	p.mu.Lock()
	pg, existed := p.pages[targetID]
	if existed {
		p.recordDestroyedOwnerLocked(targetID, targetOwner{kind: pg.kind, space: pg.space})
	} else if _, hidden := p.hiddenTargets[targetID]; hidden {
		p.recordDestroyedOwnerLocked(targetID, targetOwner{kind: protocol.WorkspaceUser, space: protocol.UserSpace})
	}
	delete(p.pages, targetID)
	delete(p.hiddenTargets, targetID)
	p.mu.Unlock()
	if existed {
		p.notifyState()
	}
}

func (p *Proxy) recordDestroyedOwnerLocked(targetID string, owner targetOwner) {
	if _, exists := p.destroyedOwners[targetID]; !exists {
		p.destroyedOrder = append(p.destroyedOrder, targetID)
	}
	p.destroyedOwners[targetID] = owner
	for len(p.destroyedOrder) > maxDestroyedTombstones {
		oldest := p.destroyedOrder[0]
		p.destroyedOrder = p.destroyedOrder[1:]
		delete(p.destroyedOwners, oldest)
	}
}

func (p *Proxy) SetAgentPaused(space string, paused bool) error {
	resolved := cmp.Or(strings.TrimSpace(space), p.defaultSpace)
	if resolved == protocol.UserSpace {
		return errors.New("chrome: cannot pause User Space")
	}
	p.mu.Lock()
	prev := p.pausedSpaces[resolved]
	if paused {
		p.pausedSpaces[resolved] = true
	} else {
		delete(p.pausedSpaces, resolved)
	}
	p.mu.Unlock()
	if prev != paused {
		p.notifyState()
	}
	return nil
}

func (p *Proxy) isAgentPaused(space string) bool {
	resolved := cmp.Or(strings.TrimSpace(space), p.defaultSpace)
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.pausedSpaces[resolved]
}

func (p *Proxy) WorkspaceState() protocol.WorkspaceState {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.workspaceStateLocked()
}

func (p *Proxy) summaryLocked(pg *trackedPage) protocol.PageSummary {
	return protocol.PageSummary{
		PageID:      pg.pageID,
		Space:       pg.space,
		Kind:        pg.kind,
		Title:       pg.title,
		URL:         pg.url,
		AgentPaused: pg.kind == protocol.WorkspaceAgent && p.pausedSpaces[pg.space],
	}
}

func (p *Proxy) workspaceStateLocked() protocol.WorkspaceState {
	tracked := make([]*trackedPage, 0, len(p.pages))
	for _, pg := range p.pages {
		tracked = append(tracked, pg)
	}
	slices.SortFunc(tracked, compareTrackedPages)

	pages := make([]protocol.PageSummary, 0, len(tracked))
	for _, pg := range tracked {
		pages = append(pages, p.summaryLocked(pg))
	}
	return protocol.WorkspaceState{Pages: pages}
}

func (p *Proxy) notifyState() {
	p.mu.RLock()
	if len(p.stateWatchers) == 0 {
		p.mu.RUnlock()
		return
	}
	snap := p.workspaceStateLocked()
	watchers := make([]chan protocol.WorkspaceState, 0, len(p.stateWatchers))
	for _, ch := range p.stateWatchers {
		watchers = append(watchers, ch)
	}
	p.mu.RUnlock()

	for _, ch := range watchers {
		publishLatest(ch, snap)
	}
}

func (p *Proxy) Serve(ctx context.Context) error {
	ln, err := net.Listen("tcp", p.listenAddr)
	if err != nil {
		return fmt.Errorf("chrome: listen cdp proxy %s: %w", p.listenAddr, err)
	}

	srv := &http.Server{Handler: http.HandlerFunc(p.serveHTTP)}
	p.mu.Lock()
	p.listener = ln
	p.server = srv
	p.boundAddr = ln.Addr().String()
	p.mu.Unlock()

	p.readyOnce.Do(func() { close(p.ready) })

	stop := context.AfterFunc(ctx, func() {
		_ = p.Close()
	})
	defer stop()

	err = srv.Serve(ln)
	if err == nil || errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (p *Proxy) Close() error {
	var closeErr error
	p.closeOnce.Do(func() {
		p.mu.Lock()
		srv := p.server
		ln := p.listener
		p.mu.Unlock()

		if srv != nil {
			shutCtx, cancel := context.WithTimeout(context.Background(), proxyShutdownTimeout)
			defer cancel()
			if err := srv.Shutdown(shutCtx); err != nil {
				closeErr = srv.Close()
			}
			return
		}
		if ln != nil {
			closeErr = ln.Close()
		}
	})
	return closeErr
}

func (p *Proxy) registerAgentPage(space string, meta targetMeta) {
	if meta.targetID == "" {
		return
	}
	p.mu.Lock()
	delete(p.hiddenTargets, meta.targetID)
	delete(p.destroyedOwners, meta.targetID)
	changed := p.upsertAgentPageEntryLocked(space, meta)
	p.mu.Unlock()
	if changed {
		p.notifyState()
	}
}

func (p *Proxy) upsertAgentPageEntryLocked(space string, meta targetMeta) bool {
	existing, ok := p.pages[meta.targetID]
	if !ok {
		p.nextOrder++
		p.pages[meta.targetID] = &trackedPage{
			pageID: meta.targetID,
			space:  space,
			kind:   protocol.WorkspaceAgent,
			title:  meta.title,
			url:    meta.url,
			order:  p.nextOrder,
		}
		return true
	}
	changed := false
	if existing.space != space || existing.kind != protocol.WorkspaceAgent {
		existing.space = space
		existing.kind = protocol.WorkspaceAgent
		changed = true
	}
	if meta.title != "" && existing.title != meta.title {
		existing.title = meta.title
		changed = true
	}
	if meta.url != "" && existing.url != meta.url {
		existing.url = meta.url
		changed = true
	}
	return changed
}

func (p *Proxy) updateTargetMeta(meta targetMeta) {
	if meta.targetID == "" {
		return
	}
	p.mu.Lock()
	pg, ok := p.pages[meta.targetID]
	changed := false
	if ok {
		if meta.title != "" && pg.title != meta.title {
			pg.title = meta.title
			changed = true
		}
		if meta.url != "" && pg.url != meta.url {
			pg.url = meta.url
			changed = true
		}
	}
	p.mu.Unlock()
	if changed {
		p.notifyState()
	}
}

func (p *Proxy) isPageOwnedBySpace(space, targetID string) bool {
	if targetID == "" {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	pg, ok := p.pages[targetID]
	return ok && pg.kind == protocol.WorkspaceAgent && pg.space == space
}

func (p *Proxy) isTargetVisible(space, targetID, targetType string) bool {
	if isIsolatedTargetType(targetType) {
		return p.isPageOwnedBySpace(space, targetID)
	}
	p.mu.RLock()
	pg, ok := p.pages[targetID]
	p.mu.RUnlock()
	if ok {
		return pg.kind == protocol.WorkspaceAgent && pg.space == space
	}
	return true
}

func (p *Proxy) markHiddenTarget(targetID string) {
	if targetID == "" {
		return
	}
	p.mu.Lock()
	if _, ok := p.pages[targetID]; !ok {
		p.hiddenTargets[targetID] = struct{}{}
	}
	p.mu.Unlock()
}

func (p *Proxy) canAttachTarget(space, targetID string) bool {
	if targetID == "" {
		return true
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if pg, ok := p.pages[targetID]; ok {
		return pg.kind == protocol.WorkspaceAgent && pg.space == space
	}
	_, hidden := p.hiddenTargets[targetID]
	return !hidden
}

func (p *Proxy) shouldForwardDestroyed(space, targetID string) bool {
	if targetID == "" {
		return true
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if pg, ok := p.pages[targetID]; ok {
		return pg.kind == protocol.WorkspaceAgent && pg.space == space
	}
	if _, hidden := p.hiddenTargets[targetID]; hidden {
		return false
	}
	if owner, ok := p.destroyedOwners[targetID]; ok {
		return owner.kind == protocol.WorkspaceAgent && owner.space == space
	}
	return true
}

func isIsolatedTargetType(targetType string) bool {
	return targetType == "" || targetType == "page" || targetType == "tab"
}

func normalizeUpstreamHost(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if !strings.Contains(trimmed, "://") {
		trimmed = "http://" + trimmed
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return strings.TrimSpace(raw)
	}
	return u.Host
}

func takeoverErrorMessage(space, method string) string {
	return fmt.Sprintf(
		"Human takeover in progress for Agent Space %q: write method %s is paused until the user resumes agent control",
		space, method,
	)
}

func compareTrackedPages(a, b *trackedPage) int {
	if a.kind != b.kind {
		if a.kind == protocol.WorkspaceUser {
			return -1
		}
		return 1
	}
	if c := cmp.Compare(a.space, b.space); c != 0 {
		return c
	}
	return cmp.Compare(a.order, b.order)
}
