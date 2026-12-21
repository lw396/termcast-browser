package chrome

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/lw396/termcast-browser/internal/protocol"
)

const (
	cdpReadLimit  = 64 << 20
	cdpOpTimeout  = 2 * time.Second
	aboutBlankURL = "about:blank"
)

var (
	ErrClientClosed  = errors.New("chrome: client closed")
	errNoFocusedPage = errors.New("chrome: no focused page attached")
)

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
	sessionID string
	params    jsontext.Value
}

type cdpTargetInfoPayload struct {
	TargetInfo cdpTargetInfo `json:"targetInfo"`
}

type cdpNavHistory struct {
	CurrentIndex int `json:"currentIndex"`
	Entries      []struct {
		ID    int    `json:"id"`
		Title string `json:"title"`
		URL   string `json:"url"`
	} `json:"entries"`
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
	zoom        float64
}

type cdpTargetInfo struct {
	TargetID string `json:"targetId"`
	Type     string `json:"type"`
	Title    string `json:"title"`
	URL      string `json:"url"`
	OpenerID string `json:"openerId"`
}

type ClientConfig struct {
	CDPAddr        string
	Proxy          *Proxy
	PreferredFocus string
}

type watcherHub[T any] struct {
	mu       sync.Mutex
	nextID   int64
	watchers map[int64]chan T
}

func (h *watcherHub[T]) subscribe() (<-chan T, func()) {
	h.mu.Lock()
	h.nextID++
	id := h.nextID
	if h.watchers == nil {
		h.watchers = make(map[int64]chan T)
	}
	ch := make(chan T, 1)
	h.watchers[id] = ch
	h.mu.Unlock()

	return ch, func() {
		h.mu.Lock()
		delete(h.watchers, id)
		h.mu.Unlock()
	}
}

func (h *watcherHub[T]) hasWatchers() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.watchers) > 0
}

func (h *watcherHub[T]) publish(val T) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, ch := range h.watchers {
		publishLatest(ch, val)
	}
}

type Client struct {
	cdpAddr        string
	proxy          *Proxy
	preferredFocus string

	nextID atomic.Int64

	writeMu sync.Mutex
	mu      sync.Mutex
	conn    *websocket.Conn
	pending map[int64]chan cdpResponse
	subs    []eventSubscription

	focusedPageID string
	sessionID     string
	pages         map[string]*managedPage
	pageOrder     []string
	sessionToPage map[string]string
	lastViewport  protocol.ResizeEvent
	zoomFactor    float64
	windowScreen  int8

	stateWatchers    watcherHub[protocol.WorkspaceState]
	focusWatchers    watcherHub[string]
	viewportWatchers watcherHub[struct{}]
	capturePacing    capturePacingState

	interactionBoostUntil atomic.Int64

	clientCtx    context.Context
	clientCancel context.CancelFunc
	done         chan struct{}
	readDone     chan struct{}
	closeOnce    sync.Once
}

func NewClient(cdpAddr string) *Client {
	return NewClientWithConfig(ClientConfig{CDPAddr: cdpAddr})
}

func NewClientWithConfig(cfg ClientConfig) *Client {
	clientCtx, clientCancel := context.WithCancel(context.Background())
	return &Client{
		cdpAddr:        cfg.CDPAddr,
		proxy:          cfg.Proxy,
		preferredFocus: cfg.PreferredFocus,
		pending:        make(map[int64]chan cdpResponse),
		pages:          make(map[string]*managedPage),
		sessionToPage:  make(map[string]string),
		clientCtx:      clientCtx,
		clientCancel:   clientCancel,
		done:           make(chan struct{}),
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
	if c.proxy != nil {
		proxyCh, unsubProxy := c.proxy.WatchState()
		c.syncAgentPages(c.proxy.agentPages())
		if c.preferredFocus != "" && c.FocusedPageID() != c.preferredFocus {
			_ = c.SelectPage(ctx, c.preferredFocus)
		}
		go c.watchProxyLoop(proxyCh, unsubProxy)
	}
	_, _ = c.call(ctx, cdpRequest{
		Method: "Target.setDiscoverTargets",
		Params: map[string]any{"discover": true},
	})
	return nil
}

func (c *Client) Done() <-chan struct{} {
	return c.done
}

func (c *Client) Close() error {
	var closeErr error
	c.closeOnce.Do(func() {
		closeErr = c.shutdownConnection()
	})

	c.mu.Lock()
	readDone := c.readDone
	c.mu.Unlock()
	if readDone != nil {
		<-readDone
	}
	return closeErr
}

func (c *Client) SetAgentPaused(space string, paused bool) error {
	if c.proxy == nil {
		return nil
	}
	return c.proxy.SetAgentPaused(space, paused)
}

func (c *Client) shutdownConnection() error {
	c.clientCancel()
	close(c.done)

	c.mu.Lock()
	conn := c.conn
	c.subs = nil
	c.mu.Unlock()

	c.failPending(ErrClientClosed)
	if conn != nil {
		return conn.CloseNow()
	}
	return nil
}

func (c *Client) WatchState() (<-chan protocol.WorkspaceState, func()) {
	return c.stateWatchers.subscribe()
}

func (c *Client) watchFocus() (<-chan string, func()) {
	return c.focusWatchers.subscribe()
}

func (c *Client) watchViewport() (<-chan struct{}, func()) {
	return c.viewportWatchers.subscribe()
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
	defer func() {
		c.closeOnce.Do(func() {
			_ = c.shutdownConnection()
		})
		close(c.readDone)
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
