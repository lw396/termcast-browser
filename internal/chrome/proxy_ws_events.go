package chrome

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"strings"
)

type targetEventInput struct {
	info               cdpTargetInfo
	raw                []byte
	allowDefer         bool
	attachedSessionID  string
	waitingForDebugger bool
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

func (s *wsProxySession) handleTargetLifecycleEvent(
	ctx context.Context,
	msg cdpMessage,
	raw []byte,
	allowDefer bool,
) error {
	var params cdpTargetInfoPayload
	if err := json.Unmarshal(msg.Params, &params); err != nil {
		return s.writeClient(ctx, raw)
	}
	return s.handleTargetEvent(ctx, targetEventInput{
		info:       params.TargetInfo,
		raw:        raw,
		allowDefer: allowDefer,
	})
}

func (s *wsProxySession) handleAttachedToTargetEvent(
	ctx context.Context,
	msg cdpMessage,
	raw []byte,
	allowDefer bool,
) error {
	var params struct {
		SessionID          string        `json:"sessionId"`
		TargetInfo         cdpTargetInfo `json:"targetInfo"`
		WaitingForDebugger bool          `json:"waitingForDebugger"`
	}
	if err := json.Unmarshal(msg.Params, &params); err != nil {
		return s.writeClient(ctx, raw)
	}
	return s.handleTargetEvent(ctx, targetEventInput{
		info:               params.TargetInfo,
		raw:                raw,
		allowDefer:         allowDefer,
		attachedSessionID:  params.SessionID,
		waitingForDebugger: params.WaitingForDebugger,
	})
}

func (s *wsProxySession) handleTargetEvent(ctx context.Context, in targetEventInput) error {
	s.claimIfOwnedOpener(in.info)
	if !s.proxy.isTargetVisible(s.space, in.info.TargetID, in.info.Type) {
		if in.allowDefer && s.deferIfCreating(in.raw) {
			return nil
		}
		s.proxy.markHiddenTarget(in.info.TargetID)
		if in.attachedSessionID != "" {
			s.blockAndDetachSession(ctx, in.attachedSessionID, in.waitingForDebugger)
		}
		return nil
	}
	s.proxy.updateTargetMeta(targetMeta{
		targetID: in.info.TargetID,
		title:    in.info.Title,
		url:      in.info.URL,
	})
	return s.writeClient(ctx, in.raw)
}

func (s *wsProxySession) handleTargetDestroyedEvent(ctx context.Context, msg cdpMessage, raw []byte) error {
	targetID := extractTargetID(msg.Params)
	visible := s.proxy.shouldForwardDestroyed(s.space, targetID)
	s.proxy.UnregisterPage(targetID)
	if !visible {
		return nil
	}
	return s.writeClient(ctx, raw)
}

func (s *wsProxySession) claimIfOwnedOpener(info cdpTargetInfo) {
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

func (s *wsProxySession) filterTargetInfosPayload(msg cdpMessage) ([]byte, bool) {
	var result struct {
		TargetInfos []jsontext.Value `json:"targetInfos"`
	}
	if err := json.Unmarshal(msg.Result, &result); err != nil {
		return nil, false
	}

	infos := make([]cdpTargetInfo, len(result.TargetInfos))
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
