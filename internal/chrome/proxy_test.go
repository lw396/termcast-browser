package chrome_test

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/protocol"
)

type fakeTarget struct {
	ID       string
	Type     string
	Title    string
	URL      string
	OpenerID string
}

type fakeUpstreamCDP struct {
	server *httptest.Server

	mu                sync.Mutex
	nextTargetNum     int
	targets           map[string]*fakeTarget
	order             []string
	activatedIDs      []string
	broughtToFront    []string
	receivedMethods   []string
	createTargetFlags []bool
	detachedSessions  []string
	resumedSessions   []string
	rejectNewWindow   bool
	conns             map[*websocket.Conn]*fakeConnState
	nextSessionNum    atomic.Int64
}

type fakeConnState struct {
	conn       *websocket.Conn
	writeMu    sync.Mutex
	discover   bool
	autoAttach bool
	waitDebug  bool
}

func newFakeUpstreamCDP(t *testing.T) *fakeUpstreamCDP {
	t.Helper()
	f := &fakeUpstreamCDP{
		targets: make(map[string]*fakeTarget),
		conns:   make(map[*websocket.Conn]*fakeConnState),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/json/version", f.handleVersion)
	mux.HandleFunc("/json/list", f.handleList)
	mux.HandleFunc("/json", f.handleList)
	mux.HandleFunc("/json/new", f.handleNew)
	mux.HandleFunc("/json/close/", f.handleClose)
	mux.HandleFunc("/json/activate/", f.handleActivate)
	mux.HandleFunc("/devtools/browser/", f.handleBrowserWS)
	mux.HandleFunc("/devtools/page/", f.handlePageWS)

	f.server = httptest.NewServer(mux)
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeUpstreamCDP) addr() string {
	return strings.TrimPrefix(f.server.URL, "http://")
}

func (f *fakeUpstreamCDP) addTarget(tgt fakeTarget) {
	f.mu.Lock()
	if tgt.Type == "" {
		tgt.Type = "page"
	}
	copyTgt := tgt
	if _, exists := f.targets[tgt.ID]; !exists {
		f.order = append(f.order, tgt.ID)
	}
	f.targets[tgt.ID] = &copyTgt
	f.mu.Unlock()
}

func (f *fakeUpstreamCDP) handleVersion(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	payload := map[string]string{
		"Browser":              "FakeChrome/1.0",
		"Protocol-Version":     "1.3",
		"webSocketDebuggerUrl": fmt.Sprintf("ws://%s/devtools/browser/fake-browser-id", r.Host),
	}
	data, _ := json.Marshal(payload)
	_, _ = w.Write(data)
}

func (f *fakeUpstreamCDP) handleList(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	items := make([]map[string]any, 0, len(f.order))
	for _, id := range f.order {
		tgt, ok := f.targets[id]
		if !ok {
			continue
		}
		items = append(items, f.targetHTTPJSON(r.Host, tgt))
	}
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	data, _ := json.Marshal(items)
	_, _ = w.Write(data)
}

func (f *fakeUpstreamCDP) handleNew(w http.ResponseWriter, r *http.Request) {
	targetURL := r.URL.RawQuery
	if targetURL == "" {
		targetURL = "about:blank"
	}
	tgt := f.createTarget(targetURL, "")
	w.Header().Set("Content-Type", "application/json")
	data, _ := json.Marshal(f.targetHTTPJSON(r.Host, tgt))
	_, _ = w.Write(data)
}

func (f *fakeUpstreamCDP) handleClose(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/json/close/")
	f.mu.Lock()
	_, ok := f.targets[id]
	if ok {
		delete(f.targets, id)
	}
	f.mu.Unlock()
	if !ok {
		http.Error(w, "No such target id", http.StatusNotFound)
		return
	}
	_, _ = w.Write([]byte("Target is closing"))
}

func (f *fakeUpstreamCDP) handleActivate(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/json/activate/")
	f.mu.Lock()
	f.activatedIDs = append(f.activatedIDs, id)
	f.mu.Unlock()
	_, _ = w.Write([]byte("Target activated"))
}

func (f *fakeUpstreamCDP) createTarget(targetURL, openerID string) *fakeTarget {
	f.mu.Lock()
	f.nextTargetNum++
	id := fmt.Sprintf("page-%d", f.nextTargetNum)
	tgt := &fakeTarget{
		ID:       id,
		Type:     "page",
		Title:    "Title " + id,
		URL:      targetURL,
		OpenerID: openerID,
	}
	f.targets[id] = tgt
	f.order = append(f.order, id)
	f.mu.Unlock()
	return tgt
}

func (f *fakeUpstreamCDP) targetHTTPJSON(host string, tgt *fakeTarget) map[string]any {
	return map[string]any{
		"id":                   tgt.ID,
		"type":                 tgt.Type,
		"title":                tgt.Title,
		"url":                  tgt.URL,
		"webSocketDebuggerUrl": fmt.Sprintf("ws://%s/devtools/page/%s", host, tgt.ID),
		"devtoolsFrontendUrl":  fmt.Sprintf("/devtools/inspector.html?ws=%s/devtools/page/%s", host, tgt.ID),
	}
}

func (f *fakeUpstreamCDP) handleBrowserWS(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()

	st := &fakeConnState{conn: conn}
	f.mu.Lock()
	f.conns[conn] = st
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		delete(f.conns, conn)
		f.mu.Unlock()
	}()

	for {
		_, data, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		f.handleWSRequest(r.Context(), st, data)
	}
}

func (f *fakeUpstreamCDP) handlePageWS(w http.ResponseWriter, r *http.Request) {
	f.handleBrowserWS(w, r)
}

type fakeWSReq struct {
	ID        int64          `json:"id"`
	Method    string         `json:"method"`
	SessionID string         `json:"sessionId,omitempty"`
	Params    jsontext.Value `json:"params,omitempty"`
}

func (f *fakeUpstreamCDP) handleWSRequest(ctx context.Context, st *fakeConnState, data []byte) {
	var req fakeWSReq
	if err := json.Unmarshal(data, &req); err != nil {
		return
	}

	f.mu.Lock()
	f.receivedMethods = append(f.receivedMethods, req.Method)
	f.mu.Unlock()

	switch req.Method {
	case "Target.getTargets":
		f.replyJSON(ctx, st, req, map[string]any{"targetInfos": f.allTargetInfos()})
	case "Target.createTarget":
		f.handleWSCreateTarget(ctx, st, req)
	case "Target.setDiscoverTargets":
		f.handleWSSetDiscover(ctx, st, req)
	case "Target.setAutoAttach":
		f.handleWSSetAutoAttach(ctx, st, req)
	case "Target.attachToTarget":
		f.handleWSAttachToTarget(ctx, st, req)
	case "Target.detachFromTarget":
		f.handleWSDetachFromTarget(ctx, st, req)
	case "Target.closeTarget":
		f.handleWSCloseTarget(ctx, st, req)
	case "Target.activateTarget":
		var params struct {
			TargetID string `json:"targetId"`
		}
		_ = json.Unmarshal(req.Params, &params)
		f.mu.Lock()
		f.activatedIDs = append(f.activatedIDs, params.TargetID)
		f.mu.Unlock()
		f.replyJSON(ctx, st, req, map[string]any{})
	case "Page.bringToFront":
		f.mu.Lock()
		f.broughtToFront = append(f.broughtToFront, req.SessionID)
		f.mu.Unlock()
		f.replyJSON(ctx, st, req, map[string]any{})
	case "Runtime.runIfWaitingForDebugger":
		f.mu.Lock()
		f.resumedSessions = append(f.resumedSessions, req.SessionID)
		f.mu.Unlock()
		f.replyJSON(ctx, st, req, map[string]any{})
	default:
		f.replyJSON(ctx, st, req, map[string]any{"echoMethod": req.Method})
	}
}

func (f *fakeUpstreamCDP) handleWSCreateTarget(ctx context.Context, st *fakeConnState, req fakeWSReq) {
	var params struct {
		URL       string `json:"url"`
		NewWindow bool   `json:"newWindow"`
	}
	_ = json.Unmarshal(req.Params, &params)

	f.mu.Lock()
	f.createTargetFlags = append(f.createTargetFlags, params.NewWindow)
	reject := f.rejectNewWindow
	f.mu.Unlock()

	if reject && params.NewWindow {
		f.replyError(ctx, st, req, "Failed to open new window")
		return
	}

	tgt := f.createTarget(params.URL, "")
	// Emit Target.targetCreated BEFORE replying to exercise real Chrome event ordering!
	f.broadcastTargetCreated(ctx, tgt)
	f.replyJSON(ctx, st, req, map[string]any{"targetId": tgt.ID})
}

func (f *fakeUpstreamCDP) handleWSSetDiscover(ctx context.Context, st *fakeConnState, req fakeWSReq) {
	var params struct {
		Discover bool `json:"discover"`
	}
	_ = json.Unmarshal(req.Params, &params)

	f.mu.Lock()
	st.discover = params.Discover
	targets := f.snapshotTargetsLocked()
	f.mu.Unlock()

	if params.Discover {
		for _, tgt := range targets {
			f.sendEvent(ctx, st, "Target.targetCreated", map[string]any{"targetInfo": targetInfoMap(tgt)})
		}
	}
	f.replyJSON(ctx, st, req, map[string]any{})
}

func (f *fakeUpstreamCDP) handleWSSetAutoAttach(ctx context.Context, st *fakeConnState, req fakeWSReq) {
	var params struct {
		AutoAttach             bool `json:"autoAttach"`
		WaitForDebuggerOnStart bool `json:"waitForDebuggerOnStart"`
	}
	_ = json.Unmarshal(req.Params, &params)

	f.mu.Lock()
	st.autoAttach = params.AutoAttach
	st.waitDebug = params.WaitForDebuggerOnStart
	targets := f.snapshotTargetsLocked()
	f.mu.Unlock()

	if params.AutoAttach {
		for _, tgt := range targets {
			sid := fmt.Sprintf("auto-sess-%d", f.nextSessionNum.Add(1))
			f.sendEvent(ctx, st, "Target.attachedToTarget", map[string]any{
				"sessionId":          sid,
				"targetInfo":         targetInfoMap(tgt),
				"waitingForDebugger": params.WaitForDebuggerOnStart,
			})
		}
	}
	f.replyJSON(ctx, st, req, map[string]any{})
}

func (f *fakeUpstreamCDP) handleWSAttachToTarget(ctx context.Context, st *fakeConnState, req fakeWSReq) {
	var params struct {
		TargetID string `json:"targetId"`
	}
	_ = json.Unmarshal(req.Params, &params)
	sid := fmt.Sprintf("sess-%d", f.nextSessionNum.Add(1))
	f.replyJSON(ctx, st, req, map[string]any{"sessionId": sid})
}

func (f *fakeUpstreamCDP) handleWSDetachFromTarget(ctx context.Context, st *fakeConnState, req fakeWSReq) {
	var params struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(req.Params, &params)
	f.mu.Lock()
	f.detachedSessions = append(f.detachedSessions, params.SessionID)
	f.mu.Unlock()
	f.replyJSON(ctx, st, req, map[string]any{})
}

func (f *fakeUpstreamCDP) handleWSCloseTarget(ctx context.Context, st *fakeConnState, req fakeWSReq) {
	var params struct {
		TargetID string `json:"targetId"`
	}
	_ = json.Unmarshal(req.Params, &params)
	f.mu.Lock()
	_, ok := f.targets[params.TargetID]
	delete(f.targets, params.TargetID)
	f.mu.Unlock()
	f.replyJSON(ctx, st, req, map[string]any{"success": ok})
}

func (f *fakeUpstreamCDP) broadcastTargetCreated(ctx context.Context, tgt *fakeTarget) {
	f.mu.Lock()
	conns := make([]*fakeConnState, 0, len(f.conns))
	for _, st := range f.conns {
		conns = append(conns, st)
	}
	f.mu.Unlock()

	for _, st := range conns {
		f.mu.Lock()
		discover := st.discover
		autoAttach := st.autoAttach
		waitDebug := st.waitDebug
		f.mu.Unlock()

		if discover {
			f.sendEvent(ctx, st, "Target.targetCreated", map[string]any{"targetInfo": targetInfoMap(tgt)})
		}
		if autoAttach {
			sid := fmt.Sprintf("auto-sess-%d", f.nextSessionNum.Add(1))
			f.sendEvent(ctx, st, "Target.attachedToTarget", map[string]any{
				"sessionId":          sid,
				"targetInfo":         targetInfoMap(tgt),
				"waitingForDebugger": waitDebug,
			})
		}
	}
}

func (f *fakeUpstreamCDP) emitTargetInfoChanged(ctx context.Context, tgt fakeTarget) {
	f.mu.Lock()
	copyTgt := tgt
	f.targets[tgt.ID] = &copyTgt
	conns := make([]*fakeConnState, 0, len(f.conns))
	for _, st := range f.conns {
		conns = append(conns, st)
	}
	f.mu.Unlock()

	for _, st := range conns {
		f.sendEvent(ctx, st, "Target.targetInfoChanged", map[string]any{"targetInfo": targetInfoMap(&copyTgt)})
	}
}

func (f *fakeUpstreamCDP) emitTargetDestroyed(ctx context.Context, targetID string) {
	f.mu.Lock()
	delete(f.targets, targetID)
	conns := make([]*fakeConnState, 0, len(f.conns))
	for _, st := range f.conns {
		conns = append(conns, st)
	}
	f.mu.Unlock()

	for _, st := range conns {
		f.sendEvent(ctx, st, "Target.targetDestroyed", map[string]any{"targetId": targetID})
	}
}

func (f *fakeUpstreamCDP) allTargetInfos() []map[string]any {
	f.mu.Lock()
	targets := f.snapshotTargetsLocked()
	f.mu.Unlock()
	infos := make([]map[string]any, 0, len(targets))
	for _, tgt := range targets {
		infos = append(infos, targetInfoMap(tgt))
	}
	return infos
}

func (f *fakeUpstreamCDP) snapshotTargetsLocked() []*fakeTarget {
	out := make([]*fakeTarget, 0, len(f.order))
	for _, id := range f.order {
		if tgt, ok := f.targets[id]; ok {
			out = append(out, tgt)
		}
	}
	return out
}

func targetInfoMap(tgt *fakeTarget) map[string]any {
	m := map[string]any{
		"targetId": tgt.ID,
		"type":     tgt.Type,
		"title":    tgt.Title,
		"url":      tgt.URL,
	}
	if tgt.OpenerID != "" {
		m["openerId"] = tgt.OpenerID
	}
	return m
}

func (f *fakeUpstreamCDP) replyJSON(ctx context.Context, st *fakeConnState, req fakeWSReq, result any) {
	payload := map[string]any{"id": req.ID, "result": result}
	if req.SessionID != "" {
		payload["sessionId"] = req.SessionID
	}
	f.writeWS(ctx, st, payload)
}

func (f *fakeUpstreamCDP) replyError(ctx context.Context, st *fakeConnState, req fakeWSReq, msg string) {
	payload := map[string]any{
		"id":    req.ID,
		"error": map[string]any{"code": -32000, "message": msg},
	}
	if req.SessionID != "" {
		payload["sessionId"] = req.SessionID
	}
	f.writeWS(ctx, st, payload)
}

func (f *fakeUpstreamCDP) sendEvent(ctx context.Context, st *fakeConnState, method string, params any) {
	f.writeWS(ctx, st, map[string]any{"method": method, "params": params})
}

func (f *fakeUpstreamCDP) writeWS(ctx context.Context, st *fakeConnState, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	st.writeMu.Lock()
	defer st.writeMu.Unlock()
	_ = st.conn.Write(ctx, websocket.MessageText, data)
}

func startTestProxy(t *testing.T, upstreamAddr string) *chrome.Proxy {
	t.Helper()
	proxy := chrome.NewProxy(chrome.ProxyConfig{
		ListenAddr:   "127.0.0.1:0",
		UpstreamAddr: upstreamAddr,
		DefaultSpace: "agent",
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- proxy.Serve(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		_ = proxy.Close()
		<-done
	})

	select {
	case <-proxy.Ready():
	case err := <-done:
		t.Fatalf("proxy.Serve() exited before ready: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for proxy ready")
	}
	return proxy
}

type rawCDPConn struct {
	t      *testing.T
	conn   *websocket.Conn
	nextID int64
	events []rawCDPMessage
}

type rawCDPMessage struct {
	ID        int64          `json:"id,omitzero"`
	Method    string         `json:"method,omitempty"`
	SessionID string         `json:"sessionId,omitempty"`
	Params    jsontext.Value `json:"params,omitempty"`
	Result    jsontext.Value `json:"result,omitempty"`
	Error     *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitzero"`
}

func dialRawCDP(t *testing.T, wsURL string) *rawCDPConn {
	t.Helper()
	conn, _, err := websocket.Dial(t.Context(), wsURL, nil)
	if err != nil {
		t.Fatalf("websocket.Dial(%s) error = %v", wsURL, err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	return &rawCDPConn{t: t, conn: conn}
}

func (c *rawCDPConn) call(method string, params any) rawCDPMessage {
	c.t.Helper()
	return c.callSession("", method, params)
}

func (c *rawCDPConn) callSession(sessionID, method string, params any) rawCDPMessage {
	c.t.Helper()
	c.nextID++
	reqID := c.nextID
	req := map[string]any{"id": reqID, "method": method}
	if sessionID != "" {
		req["sessionId"] = sessionID
	}
	if params != nil {
		req["params"] = params
	}
	payload, err := json.Marshal(req)
	if err != nil {
		c.t.Fatalf("marshal %s error = %v", method, err)
	}
	ctx, cancel := context.WithTimeout(c.t.Context(), 3*time.Second)
	defer cancel()
	if err := c.conn.Write(ctx, websocket.MessageText, payload); err != nil {
		c.t.Fatalf("ws write %s error = %v", method, err)
	}

	for {
		_, data, err := c.conn.Read(ctx)
		if err != nil {
			c.t.Fatalf("ws read waiting for %s (id=%d) error = %v", method, reqID, err)
		}
		var msg rawCDPMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			c.t.Fatalf("unmarshal ws message %q error = %v", string(data), err)
		}
		if msg.ID == reqID {
			return msg
		}
		if msg.Method != "" {
			c.events = append(c.events, msg)
		}
	}
}

func targetIDsFromGetTargets(t *testing.T, msg rawCDPMessage) []string {
	t.Helper()
	if msg.Error != nil {
		t.Fatalf("Target.getTargets returned error: %+v", msg.Error)
	}
	var res struct {
		TargetInfos []struct {
			TargetID string `json:"targetId"`
			Type     string `json:"type"`
		} `json:"targetInfos"`
	}
	if err := json.Unmarshal(msg.Result, &res); err != nil {
		t.Fatalf("unmarshal Target.getTargets result: %v", err)
	}
	ids := make([]string, 0, len(res.TargetInfos))
	for _, info := range res.TargetInfos {
		if info.Type == "" || info.Type == "page" {
			ids = append(ids, info.TargetID)
		}
	}
	return ids
}

func TestProxySetUpstreamSwitchesBackendAndClearsStalePages(t *testing.T) {
	up1 := newFakeUpstreamCDP(t)
	up2 := newFakeUpstreamCDP(t)

	proxy := startTestProxy(t, up1.addr())
	base := "http://" + proxy.Addr()

	var created1 map[string]any
	if code := httpPutJSON(t, base+"/json/new?https://one.example", &created1); code != http.StatusOK {
		t.Fatalf("PUT /json/new on up1 status = %d, want 200", code)
	}
	if len(proxy.WorkspaceState().Pages) != 1 {
		t.Fatalf("pages before SetUpstream = %+v, want 1", proxy.WorkspaceState().Pages)
	}

	proxy.SetUpstream(up2.addr())
	if len(proxy.WorkspaceState().Pages) != 0 {
		t.Fatalf("pages after SetUpstream = %+v, want stale pages cleared", proxy.WorkspaceState().Pages)
	}

	var listAfter []map[string]any
	if code := httpGetJSON(t, base+"/json/list", &listAfter); code != http.StatusOK {
		t.Fatalf("GET /json/list after SetUpstream status = %d, want 200", code)
	}
	if len(listAfter) != 0 {
		t.Fatalf("list after SetUpstream = %v, want empty", listAfter)
	}
}

func TestProxyRealChromiumSharedCookieAndSpaceIsolation(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome CDP proxy test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	cookieSrv := newCookieTestServer(t)
	proc, userPageID := startLoggedInChromium(t, ctx, cookieSrv.URL+"/set-cookie")

	proxy := startTestProxy(t, proc.CDPAddr())
	proxy.RegisterUserPage(userPageID)
	base := "http://" + proxy.Addr()

	agentDefault := dialBrowserViaVersion(t, base+"/json/version")
	agentB := dialBrowserViaVersion(t, base+"/spaces/b/json/version")
	if ids := targetIDsFromGetTargets(t, agentDefault.call("Target.getTargets", nil)); len(ids) != 0 {
		t.Fatalf("default Agent Space saw targets before creating any: %v", ids)
	}
	if ids := targetIDsFromGetTargets(t, agentB.call("Target.getTargets", nil)); len(ids) != 0 {
		t.Fatalf("space b saw targets before creating any: %v", ids)
	}

	defaultID, defaultSess := createAndAttachPage(t, agentDefault, cookieSrv.URL+"/check-cookie")
	bID, bSess := createAndAttachPage(t, agentB, cookieSrv.URL+"/check-cookie")

	waitForDocumentCookie(t, cookieWait{conn: agentDefault, sessionID: defaultSess, wantSubstr: "tb_session=shared-secret-42"})
	waitForDocumentCookie(t, cookieWait{conn: agentB, sessionID: bSess, wantSubstr: "tb_session=shared-secret-42"})

	assertSingleVisibleTarget(t, agentDefault, singleTargetCheck{
		listURL: base + "/json/list", wantID: defaultID, hiddenUserID: userPageID, hiddenOtherID: bID,
	})
	assertSingleVisibleTarget(t, agentB, singleTargetCheck{
		listURL: base + "/spaces/b/json/list", wantID: bID, hiddenUserID: userPageID, hiddenOtherID: defaultID,
	})
	assertRealChromiumPauseIsolation(t, proxy, pauseCheck{
		pausedConn: agentB, pausedSess: bSess,
		activeConn: agentDefault, activeSess: defaultSess,
	})
}

func startLoggedInChromium(t *testing.T, ctx context.Context, loginURL string) (*chrome.Process, string) {
	t.Helper()
	proc := chrome.NewProcess(chrome.ProcessConfig{
		UserDataDir:   filepath.Join(t.TempDir(), "profile"),
		InitialURL:    loginURL,
		InitialWidth:  640,
		InitialHeight: 480,
	})
	t.Cleanup(func() { _ = proc.Close() })
	if err := proc.Start(ctx); err != nil {
		t.Fatalf("proc.Start() error = %v", err)
	}
	userClient := chrome.NewClient(proc.CDPAddr())
	t.Cleanup(func() { _ = userClient.Close() })
	if err := userClient.Connect(ctx); err != nil {
		t.Fatalf("userClient.Connect() error = %v", err)
	}
	if err := userClient.Navigate(ctx, loginURL); err != nil {
		t.Fatalf("userClient.Navigate() error = %v", err)
	}
	return proc, userClient.FocusedPageID()
}

type pauseCheck struct {
	pausedConn *rawCDPConn
	pausedSess string
	activeConn *rawCDPConn
	activeSess string
}

func assertRealChromiumPauseIsolation(t *testing.T, proxy *chrome.Proxy, chk pauseCheck) {
	t.Helper()
	if err := proxy.SetAgentPaused("b", true); err != nil {
		t.Fatalf("SetAgentPaused(b, true) error = %v", err)
	}
	blocked := chk.pausedConn.callSession(chk.pausedSess, "Runtime.evaluate", map[string]any{"expression": "1+1"})
	if blocked.Error == nil || !strings.Contains(blocked.Error.Message, "Human takeover") {
		t.Fatalf("paused space b Runtime.evaluate = %+v, want Human takeover error", blocked)
	}
	if okResp := chk.activeConn.callSession(chk.activeSess, "Runtime.evaluate", map[string]any{"expression": "1+1"}); okResp.Error != nil {
		t.Fatalf("unpaused default Agent Space Runtime.evaluate error = %+v", okResp.Error)
	}
	if err := proxy.SetAgentPaused("b", false); err != nil {
		t.Fatalf("SetAgentPaused(b, false) error = %v", err)
	}
	if okResp := chk.pausedConn.callSession(chk.pausedSess, "Runtime.evaluate", map[string]any{"expression": "1+1"}); okResp.Error != nil {
		t.Fatalf("resumed space b Runtime.evaluate error = %+v", okResp.Error)
	}
}

func newCookieTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/set-cookie" {
			http.SetCookie(w, &http.Cookie{Name: "tb_session", Value: "shared-secret-42", Path: "/"})
			_, _ = w.Write([]byte(`<!doctype html><html><title>User Login</title><body>logged in</body></html>`))
			return
		}
		_, _ = fmt.Fprintf(w, `<!doctype html><html><title>Check</title><body>%s</body></html>`, r.Header.Get("Cookie"))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func dialBrowserViaVersion(t *testing.T, versionURL string) *rawCDPConn {
	t.Helper()
	var payload struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if code := httpGetJSON(t, versionURL, &payload); code != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200", versionURL, code)
	}
	return dialRawCDP(t, payload.WebSocketDebuggerURL)
}

func createAndAttachPage(t *testing.T, conn *rawCDPConn, targetURL string) (string, string) {
	t.Helper()
	createdResp := conn.call("Target.createTarget", map[string]any{"url": targetURL})
	if createdResp.Error != nil {
		t.Fatalf("Target.createTarget(%s) error = %+v", targetURL, createdResp.Error)
	}
	var created struct {
		TargetID string `json:"targetId"`
	}
	if err := json.Unmarshal(createdResp.Result, &created); err != nil {
		t.Fatalf("decode Target.createTarget: %v", err)
	}

	attachResp := conn.call("Target.attachToTarget", map[string]any{
		"targetId": created.TargetID,
		"flatten":  true,
	})
	if attachResp.Error != nil {
		t.Fatalf("Target.attachToTarget(%s) error = %+v", created.TargetID, attachResp.Error)
	}
	var attached struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(attachResp.Result, &attached); err != nil {
		t.Fatalf("decode Target.attachToTarget: %v", err)
	}
	return created.TargetID, attached.SessionID
}

type cookieWait struct {
	conn       *rawCDPConn
	sessionID  string
	wantSubstr string
}

func waitForDocumentCookie(t *testing.T, cw cookieWait) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	var last string
	for time.Now().Before(deadline) {
		resp := cw.conn.callSession(cw.sessionID, "Runtime.evaluate", map[string]any{
			"expression":    "document.readyState + '|' + document.cookie + '|' + document.body.innerText",
			"returnByValue": true,
		})
		if resp.Error == nil {
			var evalRes struct {
				Result struct {
					Value string `json:"value"`
				} `json:"result"`
			}
			if json.Unmarshal(resp.Result, &evalRes) == nil {
				last = evalRes.Result.Value
				if strings.Contains(last, cw.wantSubstr) {
					return
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for cookie %q, last eval = %q", cw.wantSubstr, last)
}

type singleTargetCheck struct {
	listURL       string
	wantID        string
	hiddenUserID  string
	hiddenOtherID string
}

func assertSingleVisibleTarget(t *testing.T, conn *rawCDPConn, check singleTargetCheck) {
	t.Helper()
	var list []map[string]any
	if code := httpGetJSON(t, check.listURL, &list); code != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200", check.listURL, code)
	}
	var listPageIDs []string
	for _, item := range list {
		id, _ := item["id"].(string)
		if id == check.hiddenUserID || id == check.hiddenOtherID {
			t.Fatalf("%s leaked hidden target %q: %v", check.listURL, id, list)
		}
		if typ, _ := item["type"].(string); typ == "" || typ == "page" {
			listPageIDs = append(listPageIDs, id)
		}
	}
	if len(listPageIDs) != 1 || listPageIDs[0] != check.wantID {
		t.Fatalf("%s page ids = %v, want only [%s]", check.listURL, listPageIDs, check.wantID)
	}

	ids := targetIDsFromGetTargets(t, conn.call("Target.getTargets", nil))
	if len(ids) != 1 || ids[0] != check.wantID {
		t.Fatalf("Target.getTargets page ids = %v, want only [%s] (hidden: %s, %s)",
			ids, check.wantID, check.hiddenUserID, check.hiddenOtherID)
	}
}

func TestProxyWatchStateNotifiesOnAgentLifecycleAndPause(t *testing.T) {
	upstream := newFakeUpstreamCDP(t)
	upstream.addTarget(fakeTarget{ID: "user-1", Title: "Personal", URL: "https://personal.test"})

	proxy := startTestProxy(t, upstream.addr())
	proxy.RegisterUserPage("user-1")

	stateCh, unsub := proxy.WatchState()
	defer unsub()

	agentConn := dialBrowserViaVersion(t, "http://"+proxy.Addr()+"/json/version")
	createdID := mustCreateTargetID(t, agentConn, "https://agent.test")

	waitForProxyState(t, stateCh, func(agents []protocol.PageSummary) bool {
		return len(agents) == 1 && agents[0].PageID == createdID && !agents[0].AgentPaused
	})
	if !proxy.IsAgentPage(createdID) || proxy.IsAgentPage("user-1") {
		t.Fatalf("IsAgentPage mismatch for %q / user-1", createdID)
	}
	proxy.RegisterUserPage(createdID)
	if !proxy.IsAgentPage(createdID) {
		t.Fatalf("RegisterUserPage overwrote Agent Space target %q", createdID)
	}

	if err := proxy.SetAgentPaused("agent", true); err != nil {
		t.Fatalf("SetAgentPaused(true) error = %v", err)
	}
	waitForProxyState(t, stateCh, func(agents []protocol.PageSummary) bool {
		return len(agents) == 1 && agents[0].AgentPaused
	})

	proxy.UnregisterPage(createdID)
	waitForProxyState(t, stateCh, func(agents []protocol.PageSummary) bool {
		return len(agents) == 0
	})
}

func mustCreateTargetID(t *testing.T, conn *rawCDPConn, targetURL string) string {
	t.Helper()
	resp := conn.call("Target.createTarget", map[string]any{"url": targetURL})
	if resp.Error != nil {
		t.Fatalf("Target.createTarget error: %+v", resp.Error)
	}
	var created struct {
		TargetID string `json:"targetId"`
	}
	if err := json.Unmarshal(resp.Result, &created); err != nil {
		t.Fatalf("decode createTarget: %v", err)
	}
	return created.TargetID
}

func hasDestroyedEvent(events []rawCDPMessage, targetID string) bool {
	for _, ev := range events {
		if ev.Method == "Target.targetDestroyed" && strings.Contains(string(ev.Params), targetID) {
			return true
		}
	}
	return false
}

func waitForProxyState(
	t *testing.T,
	ch <-chan protocol.WorkspaceState,
	pred func([]protocol.PageSummary) bool,
) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case st := <-ch:
			var agents []protocol.PageSummary
			for _, p := range st.Pages {
				if p.Kind == protocol.WorkspaceAgent {
					agents = append(agents, p)
				}
			}
			if pred(agents) {
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for Proxy WatchState update")
		}
	}
}
