//go:build unix

package e2e

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"encoding/json/jsontext"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type CDPMessage struct {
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

type CDPTestClient struct {
	t      *testing.T
	conn   *websocket.Conn
	nextID int64
}

func ReserveLocalAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve local tcp port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func DialCDPBrowser(t *testing.T, versionURL string) *CDPTestClient {
	t.Helper()
	resp, err := http.Get(versionURL)
	if err != nil {
		t.Fatalf("GET %s error = %v", versionURL, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s error = %v", versionURL, err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status = %d body = %q", versionURL, resp.StatusCode, string(body))
	}

	var version struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.Unmarshal(body, &version); err != nil || version.WebSocketDebuggerURL == "" {
		t.Fatalf("decode %s body %q error = %v", versionURL, string(body), err)
	}

	conn, _, err := websocket.Dial(t.Context(), version.WebSocketDebuggerURL, nil)
	if err != nil {
		t.Fatalf("websocket.Dial(%s) error = %v", version.WebSocketDebuggerURL, err)
	}
	conn.SetReadLimit(16 << 20)
	t.Cleanup(func() { _ = conn.CloseNow() })
	return &CDPTestClient{t: t, conn: conn}
}

func (c *CDPTestClient) Call(method string, params any) CDPMessage {
	c.t.Helper()
	return c.CallSession("", method, params)
}

func (c *CDPTestClient) CallSession(sessionID, method string, params any) CDPMessage {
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
		c.t.Fatalf("marshal %s: %v", method, err)
	}

	ctx, cancel := context.WithTimeout(c.t.Context(), 10*time.Second)
	defer cancel()
	if err := c.conn.Write(ctx, websocket.MessageText, payload); err != nil {
		c.t.Fatalf("ws write %s: %v", method, err)
	}

	for {
		_, data, err := c.conn.Read(ctx)
		if err != nil {
			c.t.Fatalf("ws read waiting for %s: %v", method, err)
		}
		var msg CDPMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		if msg.ID == reqID {
			return msg
		}
	}
}

func (c *CDPTestClient) CreateAndAttach(targetURL string) (string, string) {
	c.t.Helper()
	createdResp := c.Call("Target.createTarget", map[string]any{"url": targetURL})
	if createdResp.Error != nil {
		c.t.Fatalf("Target.createTarget(%s) error = %+v", targetURL, createdResp.Error)
	}
	var created struct {
		TargetID string `json:"targetId"`
	}
	if err := json.Unmarshal(createdResp.Result, &created); err != nil {
		c.t.Fatalf("decode createTarget: %v", err)
	}

	attachResp := c.Call("Target.attachToTarget", map[string]any{
		"targetId": created.TargetID,
		"flatten":  true,
	})
	if attachResp.Error != nil {
		c.t.Fatalf("Target.attachToTarget(%s) error = %+v", created.TargetID, attachResp.Error)
	}
	var attached struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(attachResp.Result, &attached); err != nil {
		c.t.Fatalf("decode attachToTarget: %v", err)
	}
	return created.TargetID, attached.SessionID
}

func (c *CDPTestClient) PageTargetIDs() []string {
	c.t.Helper()
	resp := c.Call("Target.getTargets", nil)
	if resp.Error != nil {
		c.t.Fatalf("Target.getTargets error = %+v", resp.Error)
	}
	var payload struct {
		TargetInfos []struct {
			TargetID string `json:"targetId"`
			Type     string `json:"type"`
		} `json:"targetInfos"`
	}
	if err := json.Unmarshal(resp.Result, &payload); err != nil {
		c.t.Fatalf("decode Target.getTargets: %v", err)
	}
	var ids []string
	for _, info := range payload.TargetInfos {
		if info.Type == "" || info.Type == "page" {
			ids = append(ids, info.TargetID)
		}
	}
	return ids
}

func (c *CDPTestClient) EvalString(sessionID, expr string) (string, bool) {
	resp := c.CallSession(sessionID, "Runtime.evaluate", map[string]any{
		"expression":    expr,
		"returnByValue": true,
	})
	if resp.Error != nil {
		return "", false
	}
	var payload struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}
	if err := json.Unmarshal(resp.Result, &payload); err != nil {
		return "", false
	}
	return payload.Result.Value, true
}

func FetchCDPPageIDs(t *testing.T, listURL string) []string {
	t.Helper()
	resp, err := http.Get(listURL)
	if err != nil {
		t.Fatalf("GET %s error = %v", listURL, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s error = %v", listURL, err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status = %d body = %q", listURL, resp.StatusCode, string(body))
	}

	var items []struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if err := json.Unmarshal(body, &items); err != nil {
		t.Fatalf("decode %s: %v", listURL, err)
	}
	var ids []string
	for _, item := range items {
		if item.Type == "" || item.Type == "page" {
			ids = append(ids, item.ID)
		}
	}
	return ids
}

func FindAgentBrowserBinary() string {
	if envBin := strings.TrimSpace(os.Getenv("AGENT_BROWSER_BIN")); envBin != "" {
		return envBin
	}
	if found, err := exec.LookPath("agent-browser"); err == nil {
		return found
	}
	return ""
}

type AgentBrowserRun struct {
	Binary  string
	CDPAddr string
	Session string
	Args    []string
}

func RunAgentBrowser(ctx context.Context, cfg AgentBrowserRun) (CommandResult, error) {
	fullArgs := []string{"--cdp", cfg.CDPAddr}
	if cfg.Session != "" {
		fullArgs = append(fullArgs, "--session", cfg.Session)
	}
	fullArgs = append(fullArgs, cfg.Args...)

	cmd := exec.CommandContext(ctx, cfg.Binary, fullArgs...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	res := CommandResult{
		Stdout: stdout.String(),
		Stderr: stderr.String(),
	}
	if err == nil {
		return res, nil
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		res.ExitCode = exitErr.ExitCode()
	}
	return res, err
}
