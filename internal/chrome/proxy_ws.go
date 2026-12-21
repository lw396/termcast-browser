package chrome

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/coder/websocket"
)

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
		http.Error(w, errNoSuchTargetID, http.StatusNotFound)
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
	return fetchBrowserWSURL(ctx, p.httpClient, "http://"+host+"/json/version")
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

func (p *Proxy) registerWSSession(cancel context.CancelFunc) func() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		cancel()
		return func() {}
	}
	p.nextWSID++
	id := p.nextWSID
	p.wsCancels[id] = cancel
	p.mu.Unlock()
	return func() {
		p.mu.Lock()
		delete(p.wsCancels, id)
		p.mu.Unlock()
	}
}

func (p *Proxy) drainWSCancelsLocked() []context.CancelFunc {
	if len(p.wsCancels) == 0 {
		return nil
	}
	cancels := make([]context.CancelFunc, 0, len(p.wsCancels))
	for _, cancel := range p.wsCancels {
		cancels = append(cancels, cancel)
	}
	clear(p.wsCancels)
	return cancels
}

func takeoverErrorMessage(space, method string) string {
	return fmt.Sprintf(
		"Human takeover in progress for Agent Space %q: write method %s is paused until the user resumes agent control",
		space, method,
	)
}

func (s *wsProxySession) run(ctx context.Context) {
	sessCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	unreg := s.proxy.registerWSSession(cancel)
	defer unreg()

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
	if s.proxy.isAgentPaused(s.space) && isAgentWriteMethod(msg.Method, msg.Params) {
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
		return true, s.replyCDPError(ctx, msg, errNoTargetFound)
	}
	return true, s.replyEmptySuccess(ctx, msg)
}

func (s *wsProxySession) interceptTargetACL(ctx context.Context, msg cdpMessage) (bool, error) {
	switch msg.Method {
	case "Target.attachToTarget", "Target.getTargetInfo", "Target.sendMessageToTarget":
		targetID := extractTargetID(msg.Params)
		if targetID != "" && !s.proxy.canAttachTarget(s.space, targetID) {
			return true, s.replyCDPError(ctx, msg, errNoTargetFound)
		}
	case "Target.closeTarget":
		targetID := extractTargetID(msg.Params)
		if targetID != "" && !s.proxy.isPageOwnedBySpace(s.space, targetID) {
			return true, s.replyCDPError(ctx, msg, errNoTargetFound)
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

type cdpProxyReply struct {
	ID        int64          `json:"id"`
	SessionID string         `json:"sessionId,omitempty"`
	Result    map[string]any `json:"result,omitzero"`
	Error     *cdpError      `json:"error,omitzero"`
}

func (s *wsProxySession) replyEmptySuccess(ctx context.Context, msg cdpMessage) error {
	return s.writeProxyReply(ctx, cdpProxyReply{
		ID:        msg.ID,
		SessionID: msg.SessionID,
		Result:    map[string]any{},
	})
}

func (s *wsProxySession) replyCDPError(ctx context.Context, msg cdpMessage, message string) error {
	return s.writeProxyReply(ctx, cdpProxyReply{
		ID:        msg.ID,
		SessionID: msg.SessionID,
		Error:     &cdpError{Code: cdpServerErrorCode, Message: message},
	})
}

func (s *wsProxySession) writeProxyReply(ctx context.Context, reply cdpProxyReply) error {
	data, err := json.Marshal(reply)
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
	if s.inFlightCreates == 0 {
		s.deferredEvents = nil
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
