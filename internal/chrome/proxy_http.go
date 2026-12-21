package chrome

import (
	"cmp"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/lw396/termcast-browser/internal/protocol"
)

type proxyRoute struct {
	space       string
	spacePrefix string
	cdpPath     string
}

type upstreamHTTPResult struct {
	body   []byte
	status int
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
	if p.isAgentPaused(route.space) {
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
		http.Error(w, errNoSuchTargetID, http.StatusNotFound)
		return
	}
	if p.isAgentPaused(route.space) {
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
		http.Error(w, errNoSuchTargetID, http.StatusNotFound)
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

func parseProxyRoute(rawPath, defaultSpace string) (proxyRoute, error) {
	rest, isScoped := strings.CutPrefix(rawPath, "/spaces/")
	if !isScoped {
		return proxyRoute{
			space:   defaultSpace,
			cdpPath: rawPath,
		}, nil
	}

	space, tail, hasTail := strings.Cut(rest, "/")
	if space == "" || space == protocol.UserSpace {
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
