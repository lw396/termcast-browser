package chrome

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/lw396/termcast-browser/internal/protocol"
)

const (
	defaultProxyListenAddr = "127.0.0.1:9222"
	defaultAgentSpace      = "agent"
	userSpaceName          = "user"
	proxyShutdownTimeout   = 2 * time.Second
	proxyHTTPBodyLimit     = 8 << 20
	cdpServerErrorCode     = -32000
	internalCDPReqIDBase   = 1 << 29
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
	width  int
	height int
	order  int64
}

type proxyRoute struct {
	space       string
	spacePrefix string
	cdpPath     string
}

type upstreamHTTPResult struct {
	body   []byte
	status int
}

type targetMeta struct {
	targetID string
	title    string
	url      string
}

type Proxy struct {
	cfg          ProxyConfig
	defaultSpace string
	httpClient   *http.Client

	ready     chan struct{}
	readyOnce sync.Once
	closeOnce sync.Once

	mu            sync.RWMutex
	upstreamHost  string
	boundAddr     string
	server        *http.Server
	listener      net.Listener
	focusedPageID string
	nextOrder     int64
	pages         map[string]*trackedPage
	hiddenTargets map[string]struct{}
	pausedSpaces  map[string]bool
	nextWatchID   atomic.Int64
	stateWatchers map[int64]chan protocol.WorkspaceState
}

func NewProxy(cfg ProxyConfig) *Proxy {
	defaultSpace := cmp.Or(strings.TrimSpace(cfg.DefaultSpace), defaultAgentSpace)
	return &Proxy{
		cfg:           cfg,
		defaultSpace:  defaultSpace,
		httpClient:    &http.Client{Timeout: 10 * time.Second},
		ready:         make(chan struct{}),
		upstreamHost:  normalizeUpstreamHost(cfg.UpstreamAddr),
		pages:         make(map[string]*trackedPage),
		hiddenTargets: make(map[string]struct{}),
		pausedSpaces:  make(map[string]bool),
		stateWatchers: make(map[int64]chan protocol.WorkspaceState),
	}
}

func (p *Proxy) Ready() <-chan struct{} {
	return p.ready
}

func (p *Proxy) Addr() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.boundAddr != "" {
		return p.boundAddr
	}
	return cmp.Or(p.cfg.ListenAddr, defaultProxyListenAddr)
}

func (p *Proxy) SetUpstream(addr string) {
	host := normalizeUpstreamHost(addr)
	p.mu.Lock()
	changed := p.upstreamHost != "" && host != "" && p.upstreamHost != host
	p.upstreamHost = host
	if changed {
		clear(p.pages)
		clear(p.hiddenTargets)
		p.focusedPageID = ""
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
	if existing, ok := p.pages[targetID]; ok {
		if existing.kind == protocol.WorkspaceAgent {
			return
		}
		existing.space = userSpaceName
		existing.kind = protocol.WorkspaceUser
	} else {
		p.nextOrder++
		p.pages[targetID] = &trackedPage{
			pageID: targetID,
			space:  userSpaceName,
			kind:   protocol.WorkspaceUser,
			order:  p.nextOrder,
		}
	}
	if p.focusedPageID == "" {
		p.focusedPageID = targetID
	}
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

func (p *Proxy) AgentPages() []protocol.PageSummary {
	state := p.WorkspaceState()
	var out []protocol.PageSummary
	for _, pg := range state.Pages {
		if pg.Kind == protocol.WorkspaceAgent {
			out = append(out, pg)
		}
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
	_, existed := p.pages[targetID]
	delete(p.pages, targetID)
	delete(p.hiddenTargets, targetID)
	if p.focusedPageID == targetID {
		p.focusedPageID = ""
	}
	p.mu.Unlock()
	if existed {
		p.notifyState()
	}
}

func (p *Proxy) SetFocusedPage(targetID string) {
	p.mu.Lock()
	p.focusedPageID = targetID
	p.mu.Unlock()
}

func (p *Proxy) SetAgentPaused(space string, paused bool) error {
	resolved := cmp.Or(strings.TrimSpace(space), p.defaultSpace)
	if resolved == userSpaceName {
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

func (p *Proxy) IsAgentPaused(space string) bool {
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

func (p *Proxy) workspaceStateLocked() protocol.WorkspaceState {
	tracked := make([]*trackedPage, 0, len(p.pages))
	for _, pg := range p.pages {
		tracked = append(tracked, pg)
	}
	slices.SortFunc(tracked, compareTrackedPages)

	pages := make([]protocol.PageSummary, 0, len(tracked))
	for _, pg := range tracked {
		pages = append(pages, protocol.PageSummary{
			PageID:      pg.pageID,
			Space:       pg.space,
			Kind:        pg.kind,
			Title:       pg.title,
			URL:         pg.url,
			AgentPaused: pg.kind == protocol.WorkspaceAgent && p.pausedSpaces[pg.space],
			Width:       pg.width,
			Height:      pg.height,
		})
	}
	return protocol.WorkspaceState{
		FocusedPageID: p.focusedPageID,
		Pages:         pages,
	}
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
		publishLatestState(ch, snap)
	}
}

func (p *Proxy) Serve(ctx context.Context) error {
	listenAddr := cmp.Or(p.cfg.ListenAddr, defaultProxyListenAddr)
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return fmt.Errorf("chrome: listen cdp proxy %s: %w", listenAddr, err)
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

func (p *Proxy) serveHTTP(w http.ResponseWriter, r *http.Request) {
	route, err := parseProxyRoute(r.URL.Path, p.defaultSpace)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	switch {
	case route.cdpPath == "/json/version":
		p.handleVersion(w, r, route)
	case route.cdpPath == "/json/list" || route.cdpPath == "/json":
		p.handleList(w, r, route)
	case route.cdpPath == "/json/new":
		p.handleNew(w, r, route)
	case strings.HasPrefix(route.cdpPath, "/json/close/"):
		p.handleClose(w, r, route)
	case strings.HasPrefix(route.cdpPath, "/json/activate/"):
		p.handleActivate(w, route)
	case route.cdpPath == "/json/protocol":
		p.handleProtocol(w, r)
	case route.cdpPath == "/devtools/browser" || strings.HasPrefix(route.cdpPath, "/devtools/browser/"):
		p.handleBrowserWS(w, r, route)
	case strings.HasPrefix(route.cdpPath, "/devtools/page/"):
		p.handlePageWS(w, r, route)
	default:
		http.NotFound(w, r)
	}
}

func (p *Proxy) handleVersion(w http.ResponseWriter, r *http.Request, route proxyRoute) {
	res, err := p.upstreamRequest(r.Context(), http.MethodGet, "/json/version")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if res.status != http.StatusOK {
		writeRawResponse(w, res.status, res.body)
		return
	}

	var payload map[string]any
	if err := json.Unmarshal(res.body, &payload); err != nil {
		http.Error(w, "invalid upstream /json/version payload", http.StatusBadGateway)
		return
	}
	proxyHost := cmp.Or(r.Host, p.Addr())
	if rawWS, ok := payload["webSocketDebuggerUrl"].(string); ok {
		payload["webSocketDebuggerUrl"] = rewriteProxyWSURL(rawWS, proxyHost, route.spacePrefix)
	}
	writeJSONResponse(w, http.StatusOK, payload)
}

func (p *Proxy) handleList(w http.ResponseWriter, r *http.Request, route proxyRoute) {
	res, err := p.upstreamRequest(r.Context(), http.MethodGet, "/json/list")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if res.status != http.StatusOK {
		writeRawResponse(w, res.status, res.body)
		return
	}

	var items []map[string]any
	if err := json.Unmarshal(res.body, &items); err != nil {
		http.Error(w, "invalid upstream /json/list payload", http.StatusBadGateway)
		return
	}

	proxyHost := cmp.Or(r.Host, p.Addr())
	visible := make([]map[string]any, 0, len(items))
	for _, item := range items {
		targetID := stringField(item, "id")
		targetType := stringField(item, "type")
		if !p.isTargetVisible(route.space, targetID, targetType) {
			continue
		}
		p.updateTargetMeta(targetMeta{
			targetID: targetID,
			title:    stringField(item, "title"),
			url:      stringField(item, "url"),
		})
		rewriteTargetHTTPURLs(item, proxyHost, route.spacePrefix)
		visible = append(visible, item)
	}
	writeJSONResponse(w, http.StatusOK, visible)
}

func (p *Proxy) handleNew(w http.ResponseWriter, r *http.Request, route proxyRoute) {
	if p.IsAgentPaused(route.space) {
		http.Error(w, takeoverErrorMessage(route.space, "/json/new"), http.StatusLocked)
		return
	}

	pathWithQuery := "/json/new"
	if r.URL.RawQuery != "" {
		pathWithQuery += "?" + r.URL.RawQuery
	}
	method := cmp.Or(r.Method, http.MethodPut)
	res, err := p.upstreamRequest(r.Context(), method, pathWithQuery)
	if err == nil && res.status == http.StatusMethodNotAllowed && method == http.MethodGet {
		res, err = p.upstreamRequest(r.Context(), http.MethodPut, pathWithQuery)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if res.status != http.StatusOK {
		writeRawResponse(w, res.status, res.body)
		return
	}

	var item map[string]any
	if err := json.Unmarshal(res.body, &item); err != nil {
		http.Error(w, "invalid upstream /json/new payload", http.StatusBadGateway)
		return
	}
	if targetID := stringField(item, "id"); targetID != "" {
		p.registerAgentPage(route.space, targetMeta{
			targetID: targetID,
			title:    stringField(item, "title"),
			url:      stringField(item, "url"),
		})
	}
	rewriteTargetHTTPURLs(item, cmp.Or(r.Host, p.Addr()), route.spacePrefix)
	writeJSONResponse(w, http.StatusOK, item)
}

func (p *Proxy) handleClose(w http.ResponseWriter, r *http.Request, route proxyRoute) {
	targetID := strings.TrimPrefix(route.cdpPath, "/json/close/")
	if !p.isPageOwnedBySpace(route.space, targetID) {
		http.Error(w, "No such target id", http.StatusNotFound)
		return
	}
	if p.IsAgentPaused(route.space) {
		http.Error(w, takeoverErrorMessage(route.space, "/json/close"), http.StatusLocked)
		return
	}

	res, err := p.upstreamRequest(r.Context(), http.MethodGet, "/json/close/"+targetID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if res.status == http.StatusOK {
		p.UnregisterPage(targetID)
	}
	writeRawResponse(w, res.status, res.body)
}

func (p *Proxy) handleActivate(w http.ResponseWriter, route proxyRoute) {
	targetID := strings.TrimPrefix(route.cdpPath, "/json/activate/")
	if !p.isPageOwnedBySpace(route.space, targetID) {
		http.Error(w, "No such target id", http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("Target activated"))
}

func (p *Proxy) handleProtocol(w http.ResponseWriter, r *http.Request) {
	res, err := p.upstreamRequest(r.Context(), http.MethodGet, "/json/protocol")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeRawResponse(w, res.status, res.body)
}

func (p *Proxy) upstreamHostAddr() (string, error) {
	p.mu.RLock()
	host := p.upstreamHost
	p.mu.RUnlock()
	if host == "" {
		return "", errors.New("chrome: upstream cdp address not configured")
	}
	return host, nil
}

func (p *Proxy) upstreamRequest(ctx context.Context, method, pathWithQuery string) (upstreamHTTPResult, error) {
	host, err := p.upstreamHostAddr()
	if err != nil {
		return upstreamHTTPResult{}, err
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+host+pathWithQuery, nil)
	if err != nil {
		return upstreamHTTPResult{}, err
	}
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return upstreamHTTPResult{}, fmt.Errorf("chrome: upstream %s %s: %w", method, pathWithQuery, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, proxyHTTPBodyLimit))
	if err != nil {
		return upstreamHTTPResult{}, err
	}
	return upstreamHTTPResult{body: body, status: resp.StatusCode}, nil
}

func (p *Proxy) registerAgentPage(space string, meta targetMeta) {
	if meta.targetID == "" {
		return
	}
	p.mu.Lock()
	delete(p.hiddenTargets, meta.targetID)
	changed := false
	if existing, ok := p.pages[meta.targetID]; ok {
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
	} else {
		p.nextOrder++
		p.pages[meta.targetID] = &trackedPage{
			pageID: meta.targetID,
			space:  space,
			kind:   protocol.WorkspaceAgent,
			title:  meta.title,
			url:    meta.url,
			order:  p.nextOrder,
		}
		changed = true
	}
	p.mu.Unlock()
	if changed {
		p.notifyState()
	}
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

func isIsolatedTargetType(targetType string) bool {
	return targetType == "" || targetType == "page" || targetType == "tab"
}

func parseProxyRoute(rawPath, defaultSpace string) (proxyRoute, error) {
	rest, isScoped := strings.CutPrefix(rawPath, "/spaces/")
	if !isScoped {
		return proxyRoute{
			space:   defaultSpace,
			cdpPath: rawPath,
		}, nil
	}

	space, tail, hasTail := strings.Cut(rest, "/")
	if space == "" || space == userSpaceName {
		return proxyRoute{}, fmt.Errorf("chrome: invalid agent space %q", space)
	}
	cdpPath := "/"
	if hasTail {
		cdpPath = "/" + tail
	}
	return proxyRoute{
		space:       space,
		spacePrefix: "/spaces/" + space,
		cdpPath:     cdpPath,
	}, nil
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

func rewriteProxyWSURL(rawWS, proxyHost, spacePrefix string) string {
	u, err := url.Parse(rawWS)
	if err != nil || u.Path == "" {
		return rawWS
	}
	u.Host = proxyHost
	u.Path = spacePrefix + u.Path
	return u.String()
}

func rewriteTargetHTTPURLs(item map[string]any, proxyHost, spacePrefix string) {
	if rawWS := stringField(item, "webSocketDebuggerUrl"); rawWS != "" {
		item["webSocketDebuggerUrl"] = rewriteProxyWSURL(rawWS, proxyHost, spacePrefix)
	}
	if rawFront := stringField(item, "devtoolsFrontendUrl"); rawFront != "" {
		item["devtoolsFrontendUrl"] = rewriteFrontendURL(rawFront, proxyHost, spacePrefix)
	}
}

func rewriteFrontendURL(rawFront, proxyHost, spacePrefix string) string {
	prefix, rest, ok := strings.Cut(rawFront, "ws=")
	if !ok {
		return rawFront
	}
	_, pathPart, hasPath := strings.Cut(rest, "/")
	if !hasPath {
		return rawFront
	}
	return prefix + "ws=" + proxyHost + spacePrefix + "/" + pathPart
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

func stringField(m map[string]any, key string) string {
	val, _ := m[key].(string)
	return val
}

func writeJSONResponse(w http.ResponseWriter, status int, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func writeRawResponse(w http.ResponseWriter, status int, body []byte) {
	w.WriteHeader(status)
	_, _ = w.Write(body)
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

func (p *Proxy) isKnownTarget(targetID string) bool {
	if targetID == "" {
		return false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if _, ok := p.pages[targetID]; ok {
		return true
	}
	_, hidden := p.hiddenTargets[targetID]
	return hidden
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

func (p *Proxy) handleBrowserWS(w http.ResponseWriter, r *http.Request, route proxyRoute) {
	upWSURL, err := p.resolveUpstreamBrowserWS(r.Context(), route.cdpPath)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	p.proxyWebSocket(w, r, wsProxyTarget{space: route.space, upstreamURL: upWSURL})
}

func (p *Proxy) handlePageWS(w http.ResponseWriter, r *http.Request, route proxyRoute) {
	targetID := strings.TrimPrefix(route.cdpPath, "/devtools/page/")
	if !p.isPageOwnedBySpace(route.space, targetID) {
		http.Error(w, "No such target id", http.StatusNotFound)
		return
	}
	host, err := p.upstreamHostAddr()
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	upWSURL := "ws://" + host + "/devtools/page/" + targetID
	p.proxyWebSocket(w, r, wsProxyTarget{space: route.space, upstreamURL: upWSURL})
}

func (p *Proxy) resolveUpstreamBrowserWS(ctx context.Context, cdpPath string) (string, error) {
	host, err := p.upstreamHostAddr()
	if err != nil {
		return "", err
	}
	if cdpPath != "/devtools/browser" && cdpPath != "/devtools/browser/" {
		return "ws://" + host + cdpPath, nil
	}
	return fetchBrowserWSURL(ctx, "http://"+host+"/json/version")
}

type wsProxyTarget struct {
	space       string
	upstreamURL string
}

type pendingWSRequest struct {
	method            string
	targetID          string
	retryPayload      []byte
	injectedNewWindow bool
}

type wsProxySession struct {
	proxy      *Proxy
	space      string
	clientConn *websocket.Conn
	upConn     *websocket.Conn
	clientWrMu sync.Mutex
	upWrMu     sync.Mutex

	mu              sync.Mutex
	nextInternalID  int64
	internalIDs     map[int64]struct{}
	pending         map[int64]pendingWSRequest
	inFlightCreates int
	deferredEvents  [][]byte
	blockedSessions map[string]struct{}
}

func (p *Proxy) proxyWebSocket(w http.ResponseWriter, r *http.Request, target wsProxyTarget) {
	upConn, _, err := websocket.Dial(r.Context(), target.upstreamURL, nil)
	if err != nil {
		http.Error(w, fmt.Sprintf("chrome: dial upstream ws: %v", err), http.StatusBadGateway)
		return
	}
	upConn.SetReadLimit(cdpReadLimit)

	clientConn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		_ = upConn.CloseNow()
		return
	}
	clientConn.SetReadLimit(cdpReadLimit)

	sess := &wsProxySession{
		proxy:           p,
		space:           target.space,
		clientConn:      clientConn,
		upConn:          upConn,
		nextInternalID:  internalCDPReqIDBase,
		internalIDs:     make(map[int64]struct{}),
		pending:         make(map[int64]pendingWSRequest),
		blockedSessions: make(map[string]struct{}),
	}
	sess.run(r.Context())
}

func (s *wsProxySession) run(ctx context.Context) {
	sessCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer s.clientConn.CloseNow()
	defer s.upConn.CloseNow()

	var wg sync.WaitGroup
	wg.Go(func() {
		defer cancel()
		s.pumpClientToUpstream(sessCtx)
	})
	wg.Go(func() {
		defer cancel()
		s.pumpUpstreamToClient(sessCtx)
	})
	<-sessCtx.Done()
	_ = s.clientConn.CloseNow()
	_ = s.upConn.CloseNow()
	wg.Wait()
}

func (s *wsProxySession) pumpClientToUpstream(ctx context.Context) {
	for {
		_, data, err := s.clientConn.Read(ctx)
		if err != nil {
			return
		}
		if err := s.handleClientMessage(ctx, data); err != nil {
			return
		}
	}
}

func (s *wsProxySession) pumpUpstreamToClient(ctx context.Context) {
	for {
		_, data, err := s.upConn.Read(ctx)
		if err != nil {
			return
		}
		if err := s.handleUpstreamMessage(ctx, data); err != nil {
			return
		}
	}
}

func (s *wsProxySession) handleClientMessage(ctx context.Context, raw []byte) error {
	var msg cdpMessage
	if err := json.Unmarshal(raw, &msg); err != nil || msg.Method == "" {
		return s.writeUpstream(ctx, raw)
	}

	if handled, err := s.interceptFocusMethod(ctx, msg); handled {
		return err
	}
	if handled, err := s.interceptTargetACL(ctx, msg); handled {
		return err
	}
	if s.proxy.IsAgentPaused(s.space) && isAgentWriteMethod(msg.Method, msg.Params) {
		return s.replyCDPError(ctx, msg, takeoverErrorMessage(s.space, msg.Method))
	}

	switch msg.Method {
	case "Target.createTarget":
		return s.forwardCreateTarget(ctx, msg, raw)
	case "Target.getTargets":
		s.recordPending(msg.ID, pendingWSRequest{method: msg.Method})
		return s.writeUpstream(ctx, raw)
	case "Target.closeTarget":
		s.recordPending(msg.ID, pendingWSRequest{
			method:   msg.Method,
			targetID: extractTargetID(msg.Params),
		})
		return s.writeUpstream(ctx, raw)
	default:
		return s.writeUpstream(ctx, raw)
	}
}

func (s *wsProxySession) interceptFocusMethod(ctx context.Context, msg cdpMessage) (bool, error) {
	if msg.Method == "Page.bringToFront" {
		return true, s.replyEmptySuccess(ctx, msg)
	}
	if msg.Method != "Target.activateTarget" {
		return false, nil
	}
	targetID := extractTargetID(msg.Params)
	if targetID != "" && !s.proxy.isPageOwnedBySpace(s.space, targetID) {
		return true, s.replyCDPError(ctx, msg, "No target with given id found")
	}
	return true, s.replyEmptySuccess(ctx, msg)
}

func (s *wsProxySession) interceptTargetACL(ctx context.Context, msg cdpMessage) (bool, error) {
	switch msg.Method {
	case "Target.attachToTarget", "Target.getTargetInfo":
		targetID := extractTargetID(msg.Params)
		if targetID != "" && !s.proxy.canAttachTarget(s.space, targetID) {
			return true, s.replyCDPError(ctx, msg, "No target with given id found")
		}
	case "Target.closeTarget":
		targetID := extractTargetID(msg.Params)
		if targetID != "" && !s.proxy.isPageOwnedBySpace(s.space, targetID) {
			return true, s.replyCDPError(ctx, msg, "No target with given id found")
		}
	case "Target.sendMessageToTarget":
		targetID := extractTargetID(msg.Params)
		if targetID != "" && !s.proxy.canAttachTarget(s.space, targetID) {
			return true, s.replyCDPError(ctx, msg, "No target with given id found")
		}
	}
	return false, nil
}

func (s *wsProxySession) forwardCreateTarget(ctx context.Context, msg cdpMessage, raw []byte) error {
	modified, injected := injectNewWindowParam(raw)
	s.mu.Lock()
	s.pending[msg.ID] = pendingWSRequest{
		method:            "Target.createTarget",
		retryPayload:      slices.Clone(raw),
		injectedNewWindow: injected,
	}
	s.inFlightCreates++
	s.mu.Unlock()

	if err := s.writeUpstream(ctx, modified); err != nil {
		s.cancelInFlightCreate(msg.ID)
		return err
	}
	return nil
}

func (s *wsProxySession) handleUpstreamMessage(ctx context.Context, raw []byte) error {
	var msg cdpMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		return s.writeClient(ctx, raw)
	}
	if msg.ID != 0 {
		return s.handleUpstreamResponse(ctx, msg, raw)
	}
	if msg.Method != "" {
		return s.handleUpstreamEvent(ctx, msg, raw, true)
	}
	return s.writeClient(ctx, raw)
}

func (s *wsProxySession) handleUpstreamResponse(ctx context.Context, msg cdpMessage, raw []byte) error {
	if s.consumeInternalID(msg.ID) {
		return nil
	}
	req, ok := s.takePending(msg.ID)
	if !ok {
		return s.writeClient(ctx, raw)
	}

	switch req.method {
	case "Target.getTargets":
		return s.handleGetTargetsResponse(ctx, msg, raw)
	case "Target.createTarget":
		return s.handleCreateTargetResponse(ctx, req, msg, raw)
	case "Target.closeTarget":
		if msg.Error == nil {
			s.proxy.UnregisterPage(req.targetID)
		}
		return s.writeClient(ctx, raw)
	default:
		return s.writeClient(ctx, raw)
	}
}

func (s *wsProxySession) handleGetTargetsResponse(ctx context.Context, msg cdpMessage, raw []byte) error {
	if msg.Error != nil || len(msg.Result) == 0 {
		return s.writeClient(ctx, raw)
	}
	filtered, ok := s.filterTargetInfosPayload(msg)
	if !ok {
		return s.writeClient(ctx, raw)
	}
	return s.writeClient(ctx, filtered)
}

func (s *wsProxySession) handleCreateTargetResponse(
	ctx context.Context,
	req pendingWSRequest,
	msg cdpMessage,
	raw []byte,
) error {
	if msg.Error != nil && req.injectedNewWindow {
		s.recordPending(msg.ID, pendingWSRequest{method: "Target.createTarget"})
		return s.writeUpstream(ctx, req.retryPayload)
	}

	if msg.Error == nil {
		if targetID := extractTargetID(msg.Result); targetID != "" {
			s.proxy.registerAgentPage(s.space, targetMeta{targetID: targetID})
		}
	}

	deferred := s.finishInFlightCreate()
	for _, evRaw := range deferred {
		var evMsg cdpMessage
		if err := json.Unmarshal(evRaw, &evMsg); err != nil {
			continue
		}
		if err := s.handleUpstreamEvent(ctx, evMsg, evRaw, false); err != nil {
			return err
		}
	}
	return s.writeClient(ctx, raw)
}

func (s *wsProxySession) handleUpstreamEvent(ctx context.Context, msg cdpMessage, raw []byte, allowDefer bool) error {
	if msg.SessionID != "" && s.isBlockedSession(msg.SessionID) {
		return nil
	}

	switch msg.Method {
	case "Target.targetCreated", "Target.targetInfoChanged":
		return s.handleTargetLifecycleEvent(ctx, msg, raw, allowDefer)
	case "Target.attachedToTarget":
		return s.handleAttachedToTargetEvent(ctx, msg, raw, allowDefer)
	case "Target.detachedFromTarget":
		var params struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(msg.Params, &params)
		if s.unblockSession(params.SessionID) {
			return nil
		}
		return s.writeClient(ctx, raw)
	case "Target.targetDestroyed":
		return s.handleTargetDestroyedEvent(ctx, msg, raw)
	default:
		return s.writeClient(ctx, raw)
	}
}

type targetInfoEnvelope struct {
	TargetID string `json:"targetId"`
	Type     string `json:"type"`
	Title    string `json:"title"`
	URL      string `json:"url"`
	OpenerID string `json:"openerId"`
}

func (s *wsProxySession) handleTargetLifecycleEvent(
	ctx context.Context,
	msg cdpMessage,
	raw []byte,
	allowDefer bool,
) error {
	var params struct {
		TargetInfo targetInfoEnvelope `json:"targetInfo"`
	}
	if err := json.Unmarshal(msg.Params, &params); err != nil {
		return s.writeClient(ctx, raw)
	}
	info := params.TargetInfo
	s.claimIfOwnedOpener(info)

	if !s.proxy.isTargetVisible(s.space, info.TargetID, info.Type) {
		if allowDefer && s.deferIfCreating(raw) {
			return nil
		}
		s.proxy.markHiddenTarget(info.TargetID)
		return nil
	}
	s.proxy.updateTargetMeta(targetMeta{targetID: info.TargetID, title: info.Title, url: info.URL})
	return s.writeClient(ctx, raw)
}

func (s *wsProxySession) handleAttachedToTargetEvent(
	ctx context.Context,
	msg cdpMessage,
	raw []byte,
	allowDefer bool,
) error {
	var params struct {
		SessionID          string             `json:"sessionId"`
		TargetInfo         targetInfoEnvelope `json:"targetInfo"`
		WaitingForDebugger bool               `json:"waitingForDebugger"`
	}
	if err := json.Unmarshal(msg.Params, &params); err != nil {
		return s.writeClient(ctx, raw)
	}
	info := params.TargetInfo
	s.claimIfOwnedOpener(info)

	if !s.proxy.isTargetVisible(s.space, info.TargetID, info.Type) {
		if allowDefer && s.deferIfCreating(raw) {
			return nil
		}
		s.proxy.markHiddenTarget(info.TargetID)
		s.blockAndDetachSession(ctx, params.SessionID, params.WaitingForDebugger)
		return nil
	}
	s.proxy.updateTargetMeta(targetMeta{targetID: info.TargetID, title: info.Title, url: info.URL})
	return s.writeClient(ctx, raw)
}

func (s *wsProxySession) handleTargetDestroyedEvent(ctx context.Context, msg cdpMessage, raw []byte) error {
	targetID := extractTargetID(msg.Params)
	visible := !s.proxy.isKnownTarget(targetID) || s.proxy.isPageOwnedBySpace(s.space, targetID)
	s.proxy.UnregisterPage(targetID)
	if !visible {
		return nil
	}
	return s.writeClient(ctx, raw)
}

func (s *wsProxySession) claimIfOwnedOpener(info targetInfoEnvelope) {
	if info.OpenerID == "" || info.TargetID == "" || !isIsolatedTargetType(info.Type) {
		return
	}
	if !s.proxy.isPageOwnedBySpace(s.space, info.OpenerID) {
		return
	}
	s.proxy.registerAgentPage(s.space, targetMeta{
		targetID: info.TargetID,
		title:    info.Title,
		url:      info.URL,
	})
}

func (s *wsProxySession) blockAndDetachSession(ctx context.Context, sessionID string, waiting bool) {
	if sessionID == "" {
		return
	}
	s.mu.Lock()
	s.blockedSessions[sessionID] = struct{}{}
	s.mu.Unlock()

	if waiting {
		_ = s.sendInternalCommand(ctx, cdpRequest{
			Method:    "Runtime.runIfWaitingForDebugger",
			SessionID: sessionID,
		})
	}
	_ = s.sendInternalCommand(ctx, cdpRequest{
		Method: "Target.detachFromTarget",
		Params: map[string]any{"sessionId": sessionID},
	})
}

func (s *wsProxySession) sendInternalCommand(ctx context.Context, req cdpRequest) error {
	s.mu.Lock()
	s.nextInternalID++
	req.ID = s.nextInternalID
	s.internalIDs[req.ID] = struct{}{}
	s.mu.Unlock()

	payload, err := json.Marshal(req)
	if err != nil {
		return err
	}
	return s.writeUpstream(ctx, payload)
}

func (s *wsProxySession) filterTargetInfosPayload(msg cdpMessage) ([]byte, bool) {
	var result struct {
		TargetInfos []jsontext.Value `json:"targetInfos"`
	}
	if err := json.Unmarshal(msg.Result, &result); err != nil {
		return nil, false
	}

	infos := make([]targetInfoEnvelope, len(result.TargetInfos))
	for i, rawInfo := range result.TargetInfos {
		_ = json.Unmarshal(rawInfo, &infos[i])
		s.claimIfOwnedOpener(infos[i])
	}

	visible := make([]jsontext.Value, 0, len(result.TargetInfos))
	for i, rawInfo := range result.TargetInfos {
		info := infos[i]
		if !s.proxy.isTargetVisible(s.space, info.TargetID, info.Type) {
			s.proxy.markHiddenTarget(info.TargetID)
			continue
		}
		s.proxy.updateTargetMeta(targetMeta{targetID: info.TargetID, title: info.Title, url: info.URL})
		visible = append(visible, rawInfo)
	}

	resp := map[string]any{
		"id":     msg.ID,
		"result": map[string]any{"targetInfos": visible},
	}
	if msg.SessionID != "" {
		resp["sessionId"] = msg.SessionID
	}
	data, err := json.Marshal(resp)
	if err != nil {
		return nil, false
	}
	return data, true
}

func (s *wsProxySession) replyEmptySuccess(ctx context.Context, msg cdpMessage) error {
	resp := map[string]any{"id": msg.ID, "result": map[string]any{}}
	if msg.SessionID != "" {
		resp["sessionId"] = msg.SessionID
	}
	data, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	return s.writeClient(ctx, data)
}

func (s *wsProxySession) replyCDPError(ctx context.Context, msg cdpMessage, message string) error {
	resp := map[string]any{
		"id":    msg.ID,
		"error": cdpError{Code: cdpServerErrorCode, Message: message},
	}
	if msg.SessionID != "" {
		resp["sessionId"] = msg.SessionID
	}
	data, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	return s.writeClient(ctx, data)
}

func (s *wsProxySession) writeClient(ctx context.Context, data []byte) error {
	s.clientWrMu.Lock()
	defer s.clientWrMu.Unlock()
	return s.clientConn.Write(ctx, websocket.MessageText, data)
}

func (s *wsProxySession) writeUpstream(ctx context.Context, data []byte) error {
	s.upWrMu.Lock()
	defer s.upWrMu.Unlock()
	return s.upConn.Write(ctx, websocket.MessageText, data)
}

func (s *wsProxySession) recordPending(id int64, req pendingWSRequest) {
	s.mu.Lock()
	s.pending[id] = req
	s.mu.Unlock()
}

func (s *wsProxySession) takePending(id int64) (pendingWSRequest, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	req, ok := s.pending[id]
	if ok {
		delete(s.pending, id)
	}
	return req, ok
}

func (s *wsProxySession) consumeInternalID(id int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.internalIDs[id]; !ok {
		return false
	}
	delete(s.internalIDs, id)
	return true
}

func (s *wsProxySession) deferIfCreating(raw []byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inFlightCreates <= 0 {
		return false
	}
	s.deferredEvents = append(s.deferredEvents, slices.Clone(raw))
	return true
}

func (s *wsProxySession) finishInFlightCreate() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inFlightCreates > 0 {
		s.inFlightCreates--
	}
	if s.inFlightCreates > 0 || len(s.deferredEvents) == 0 {
		return nil
	}
	out := s.deferredEvents
	s.deferredEvents = nil
	return out
}

func (s *wsProxySession) cancelInFlightCreate(id int64) {
	s.mu.Lock()
	delete(s.pending, id)
	if s.inFlightCreates > 0 {
		s.inFlightCreates--
	}
	s.mu.Unlock()
}

func (s *wsProxySession) isBlockedSession(sessionID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.blockedSessions[sessionID]
	return ok
}

func (s *wsProxySession) unblockSession(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.blockedSessions[sessionID]; !ok {
		return false
	}
	delete(s.blockedSessions, sessionID)
	return true
}

func injectNewWindowParam(raw []byte) ([]byte, bool) {
	var msg map[string]any
	if err := json.Unmarshal(raw, &msg); err != nil {
		return raw, false
	}
	params, ok := msg["params"].(map[string]any)
	if !ok {
		params = make(map[string]any)
		msg["params"] = params
	}
	if _, exists := params["newWindow"]; exists {
		return raw, false
	}
	params["newWindow"] = true
	encoded, err := json.Marshal(msg)
	if err != nil {
		return raw, false
	}
	return encoded, true
}

func extractTargetID(raw jsontext.Value) string {
	if len(raw) == 0 {
		return ""
	}
	var payload struct {
		TargetID string `json:"targetId"`
	}
	_ = json.Unmarshal(raw, &payload)
	return payload.TargetID
}

func isAgentWriteMethod(method string, params jsontext.Value) bool {
	if method == "Target.sendMessageToTarget" {
		var inner struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(params, &inner) == nil && inner.Message != "" {
			var nested cdpMessage
			if json.Unmarshal([]byte(inner.Message), &nested) == nil {
				return isAgentWriteMethod(nested.Method, nested.Params)
			}
		}
		return false
	}

	domain, action, ok := strings.Cut(method, ".")
	if !ok {
		return false
	}
	switch domain {
	case "Input", "Emulation":
		return true
	case "Page":
		return isPageWriteAction(action)
	case "Runtime":
		return isRuntimeWriteAction(action)
	case "DOM":
		return isDOMWriteAction(action)
	case "DOMStorage":
		return action == "setDOMStorageItem" || action == "removeDOMStorageItem" || action == "clear"
	case "Network":
		return isNetworkWriteAction(action)
	case "Storage":
		return strings.HasPrefix(action, "clear") || strings.HasPrefix(action, "set") || strings.HasPrefix(action, "delete")
	case "Target":
		return action == "createTarget" || action == "closeTarget"
	case "Browser":
		return action == "close" || action == "crash" || action == "setWindowBounds"
	default:
		return false
	}
}

func isPageWriteAction(action string) bool {
	switch action {
	case "navigate", "reload", "navigateToHistoryEntry", "setDocumentContent",
		"handleJavaScriptDialog", "setInterceptFileChooserDialog", "stopLoading",
		"close", "crash", "resetNavigationHistory",
		"addScriptToEvaluateOnNewDocument", "removeScriptToEvaluateOnNewDocument":
		return true
	default:
		return false
	}
}

func isRuntimeWriteAction(action string) bool {
	switch action {
	case "evaluate", "callFunctionOn", "runScript", "compileScript", "awaitPromise":
		return true
	default:
		return false
	}
}

func isDOMWriteAction(action string) bool {
	return strings.HasPrefix(action, "set") ||
		strings.HasPrefix(action, "remove") ||
		action == "moveTo" ||
		action == "copyTo" ||
		action == "focus" ||
		action == "undo" ||
		action == "redo"
}

func isNetworkWriteAction(action string) bool {
	switch action {
	case "setCookie", "setCookies", "deleteCookies", "clearBrowserCookies", "clearBrowserCache":
		return true
	default:
		return false
	}
}
