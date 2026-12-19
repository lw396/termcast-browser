package chrome

import (
	"context"
	json "encoding/json/v2"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const (
	cdpReadLimit      = 64 << 20
	cdpAckTimeout     = 2 * time.Second
	cdpShutdownGrace  = 1 * time.Second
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

type Client struct {
	cdpAddr string

	nextID atomic.Int64

	writeMu sync.Mutex
	mu      sync.Mutex
	conn    *websocket.Conn
	pending map[int64]chan cdpResponse
	subs    []eventSubscription

	focusedPageID string
	sessionID     string

	done      chan struct{}
	readDone  chan struct{}
	closeOnce sync.Once
}

func NewClient(cdpAddr string) *Client {
	return &Client{
		cdpAddr: cdpAddr,
		pending: make(map[int64]chan cdpResponse),
		done:    make(chan struct{}),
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

	if err := c.attachInitialPage(ctx); err != nil {
		_ = c.Close()
		return err
	}
	return nil
}

func (c *Client) FocusedPageID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.focusedPageID
}

func (c *Client) Done() <-chan struct{} {
	return c.done
}

func (c *Client) Navigate(ctx context.Context, targetURL string) error {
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

func (c *Client) CaptureScreenshot(ctx context.Context) (CapturedFrame, error) {
	sessionID := c.focusedSessionID()
	if sessionID == "" {
		return CapturedFrame{}, errors.New("chrome: no focused page attached")
	}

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

func (c *Client) attachInitialPage(ctx context.Context) error {
	targetID, err := c.findOrCreatePageTarget(ctx)
	if err != nil {
		return err
	}

	raw, err := c.call(ctx, cdpRequest{
		Method: "Target.attachToTarget",
		Params: map[string]any{
			"targetId": targetID,
			"flatten":  true,
		},
	})
	if err != nil {
		return fmt.Errorf("chrome: attach target %s: %w", targetID, err)
	}

	var attached struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &attached); err != nil {
		return fmt.Errorf("chrome: decode attach response: %w", err)
	}
	if attached.SessionID == "" {
		return errors.New("chrome: empty sessionId from Target.attachToTarget")
	}

	c.mu.Lock()
	c.focusedPageID = targetID
	c.sessionID = attached.SessionID
	c.mu.Unlock()

	if _, err := c.call(ctx, cdpRequest{
		Method: "Target.activateTarget",
		Params: map[string]any{"targetId": targetID},
	}); err != nil {
		return fmt.Errorf("chrome: activate target %s: %w", targetID, err)
	}

	if _, err := c.call(ctx, cdpRequest{
		Method:    "Page.enable",
		SessionID: attached.SessionID,
	}); err != nil {
		return fmt.Errorf("chrome: Page.enable: %w", err)
	}
	return nil
}

func (c *Client) findOrCreatePageTarget(ctx context.Context) (string, error) {
	raw, err := c.call(ctx, cdpRequest{Method: "Target.getTargets"})
	if err != nil {
		return "", fmt.Errorf("chrome: Target.getTargets: %w", err)
	}

	var list struct {
		TargetInfos []struct {
			TargetID string `json:"targetId"`
			Type     string `json:"type"`
			URL      string `json:"url"`
		} `json:"targetInfos"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return "", fmt.Errorf("chrome: decode Target.getTargets: %w", err)
	}

	var fallbackID string
	for _, info := range list.TargetInfos {
		if info.Type != "page" {
			continue
		}
		if info.URL != "" && info.URL != "about:blank" {
			return info.TargetID, nil
		}
		if fallbackID == "" {
			fallbackID = info.TargetID
		}
	}
	if fallbackID != "" {
		return fallbackID, nil
	}

	createdRaw, err := c.call(ctx, cdpRequest{
		Method: "Target.createTarget",
		Params: map[string]any{"url": "about:blank"},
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
	return created.TargetID, nil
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
