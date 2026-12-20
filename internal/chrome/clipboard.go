package chrome

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"sync"
)

const (
	clipboardBindingName = "__termcastClipboardCopy"
	clipboardQueueSize   = 8
)

const clipboardHookScript = `(() => {
  const FLAG = '__termcastClipboardHooked';
  if (window[FLAG]) return;
  try {
    Object.defineProperty(window, FLAG, { value: true, configurable: false });
  } catch (_) {
    window[FLAG] = true;
  }

  const emit = (value) => {
    if (typeof value !== 'string' || value.length === 0) return;
    const send = window.__termcastClipboardCopy;
    if (typeof send === 'function') {
      try { send(value); } catch (_) {}
    }
  };

  const readSelection = () => {
    const el = document.activeElement;
    if (el && (el.tagName === 'INPUT' || el.tagName === 'TEXTAREA')) {
      try {
        const start = el.selectionStart;
        const end = el.selectionEnd;
        if (typeof start === 'number' && typeof end === 'number' && end > start) {
          return el.value.slice(start, end);
        }
      } catch (_) {}
    }
    const sel = window.getSelection ? window.getSelection() : null;
    return sel ? sel.toString() : '';
  };

  let activeCopy = null;
  if (typeof DataTransfer !== 'undefined' && DataTransfer.prototype && typeof DataTransfer.prototype.setData === 'function') {
    const origSetData = DataTransfer.prototype.setData;
    DataTransfer.prototype.setData = function(type, data) {
      if (activeCopy && typeof type === 'string') {
        const lower = type.toLowerCase();
        if (lower === 'text/plain' || lower === 'text') {
          activeCopy.data = String(data ?? '');
        }
      }
      return origSetData.call(this, type, data);
    };
  }

  const onCopyOrCut = (event) => {
    const state = { data: null, fallback: readSelection() };
    const prev = activeCopy;
    activeCopy = state;
    queueMicrotask(() => {
      if (activeCopy === state) {
        activeCopy = prev;
      }
      if (state.data !== null) {
        emit(state.data);
      } else if (!event.defaultPrevented && state.fallback) {
        emit(state.fallback);
      }
    });
  };
  window.addEventListener('copy', onCopyOrCut, true);
  window.addEventListener('cut', onCopyOrCut, true);

  if (typeof Clipboard !== 'undefined' && Clipboard.prototype) {
    if (typeof Clipboard.prototype.writeText === 'function') {
      const origWriteText = Clipboard.prototype.writeText;
      Clipboard.prototype.writeText = function(text) {
        emit(String(text ?? ''));
        return origWriteText.call(this, text);
      };
    }
    if (typeof Clipboard.prototype.write === 'function') {
      const origWrite = Clipboard.prototype.write;
      Clipboard.prototype.write = function(items) {
        if (Array.isArray(items)) {
          for (const item of items) {
            if (item && Array.isArray(item.types) && item.types.includes('text/plain') && typeof item.getType === 'function') {
              item.getType('text/plain').then((blob) => blob.text()).then(emit).catch(() => {});
              break;
            }
          }
        }
        return origWrite.call(this, items);
      };
    }
  }
})();`

type clipboardWatcher struct {
	client *Client
	out    chan string

	mu     sync.Mutex
	closed bool
	hooked map[string]bool
}

func (c *Client) InsertText(ctx context.Context, text string) error {
	if text == "" {
		return nil
	}
	sessionID := c.focusedSessionID()
	if sessionID == "" {
		return errNoFocusedPage
	}
	_, err := c.call(ctx, cdpRequest{
		Method:    "Input.insertText",
		SessionID: sessionID,
		Params:    map[string]any{"text": text},
	})
	return err
}

func (c *Client) StartClipboard(ctx context.Context) (<-chan string, error) {
	sessionID := c.focusedSessionID()
	if sessionID == "" {
		return nil, errNoFocusedPage
	}

	w := &clipboardWatcher{
		client: c,
		out:    make(chan string, clipboardQueueSize),
		hooked: make(map[string]bool),
	}

	unsubBinding := c.subscribe("Runtime.bindingCalled", w.handleBindingCalled)
	if err := w.ensureHooked(ctx, sessionID); err != nil {
		unsubBinding()
		close(w.out)
		return nil, err
	}

	focusCh, unsubFocus := c.watchFocus()
	go w.run(ctx, focusCh, func() {
		unsubFocus()
		unsubBinding()
	})
	return w.out, nil
}

func (w *clipboardWatcher) run(ctx context.Context, focusCh <-chan string, cleanup func()) {
	defer func() {
		cleanup()
		w.mu.Lock()
		w.closed = true
		close(w.out)
		w.mu.Unlock()
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case <-w.client.Done():
			return
		case nextSession := <-focusCh:
			if nextSession != "" {
				_ = w.ensureHooked(ctx, nextSession)
			}
		}
	}
}

func (w *clipboardWatcher) handleBindingCalled(evt cdpEvent) {
	if evt.sessionID == "" || evt.sessionID != w.client.focusedSessionID() {
		return
	}
	var payload struct {
		Name    string `json:"name"`
		Payload string `json:"payload"`
	}
	if err := json.Unmarshal(evt.params, &payload); err != nil {
		return
	}
	if payload.Name != clipboardBindingName || payload.Payload == "" {
		return
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	enqueueLatestString(w.out, payload.Payload)
}

func (w *clipboardWatcher) ensureHooked(ctx context.Context, sessionID string) error {
	w.mu.Lock()
	if w.hooked[sessionID] {
		w.mu.Unlock()
		return nil
	}
	w.mu.Unlock()

	if err := w.client.installClipboardHook(ctx, sessionID); err != nil {
		return err
	}

	w.mu.Lock()
	w.hooked[sessionID] = true
	w.mu.Unlock()
	return nil
}

func (c *Client) installClipboardHook(ctx context.Context, sessionID string) error {
	calls := []cdpRequest{
		{Method: "Runtime.enable", SessionID: sessionID},
		{
			Method:    "Runtime.addBinding",
			SessionID: sessionID,
			Params:    map[string]any{"name": clipboardBindingName},
		},
		{
			Method:    "Page.addScriptToEvaluateOnNewDocument",
			SessionID: sessionID,
			Params:    map[string]any{"source": clipboardHookScript},
		},
	}
	for _, req := range calls {
		if _, err := c.call(ctx, req); err != nil {
			return err
		}
	}

	_, err := c.call(ctx, cdpRequest{
		Method:    "Runtime.evaluate",
		SessionID: sessionID,
		Params:    map[string]any{"expression": clipboardHookScript},
	})
	if err != nil && (errors.Is(err, ErrClientClosed) || ctx.Err() != nil) {
		return err
	}
	return nil
}

func enqueueLatestString(ch chan string, val string) {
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
