package chrome

import (
	"cmp"
	"context"
	"fmt"
)

type screencastRestartSpec struct {
	stopSession  string
	startSession string
	format       ScreencastFormat
}

func (c *Client) startScreencastCommand(ctx context.Context, sessionID string, format ScreencastFormat) error {
	format = cmp.Or(format, defaultScreencastFormat)
	params := map[string]any{
		"format":        string(format),
		"everyNthFrame": defaultEveryNthFrame,
	}
	if format == ScreencastFormatJPEG {
		params["quality"] = defaultScreencastQuality
	}
	if bounds := scaledScreencastBounds(c.expectedUserViewport(sessionID), c.currentMotionScale()); bounds.width > 0 && bounds.height > 0 {
		params["maxWidth"] = bounds.width
		params["maxHeight"] = bounds.height
	}
	_, err := c.call(ctx, cdpRequest{
		Method:    "Page.startScreencast",
		SessionID: sessionID,
		Params:    params,
	})
	if err != nil {
		return fmt.Errorf("chrome: Page.startScreencast: %w", err)
	}
	return nil
}

func (c *Client) stopScreencastBestEffort(sessionID string) {
	stopCtx, cancel := context.WithTimeout(context.Background(), cdpShutdownGrace)
	defer cancel()
	_ = c.sendAsync(stopCtx, cdpRequest{
		Method:    "Page.stopScreencast",
		SessionID: sessionID,
	})
}

func (c *Client) restartScreencast(ctx context.Context, spec screencastRestartSpec) error {
	if spec.stopSession != "" {
		c.stopScreencastBestEffort(spec.stopSession)
	}
	startCtx, cancel := context.WithTimeout(ctx, cdpOpTimeout)
	defer cancel()
	return c.startScreencastCommand(startCtx, spec.startSession, spec.format)
}

func normalizeScreencastFormat(format, fallback ScreencastFormat) ScreencastFormat {
	switch format {
	case ScreencastFormatJPEG, ScreencastFormatPNG:
		return format
	default:
		return cmp.Or(fallback, defaultScreencastFormat)
	}
}

func parseDecodedScreencastFormat(format string) ScreencastFormat {
	switch format {
	case string(ScreencastFormatPNG):
		return ScreencastFormatPNG
	case string(ScreencastFormatJPEG):
		return ScreencastFormatJPEG
	default:
		return ""
	}
}

func drainFormatChanges(ch <-chan ScreencastFormat) {
	if ch == nil {
		return
	}
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return
			}
		default:
			return
		}
	}
}

func (r *captureRunner) currentFormat() ScreencastFormat {
	r.mu.Lock()
	defer r.mu.Unlock()
	return cmp.Or(r.activeFormat, r.opts.Format)
}

func (r *captureRunner) applyFormatChange(ctx context.Context, requested ScreencastFormat) {
	next := normalizeScreencastFormat(requested, r.opts.Format)

	r.mu.Lock()
	curSession := r.session
	if curSession == "" || r.activeFormat == next {
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()

	err := r.client.restartScreencast(ctx, screencastRestartSpec{
		stopSession:  curSession,
		startSession: curSession,
		format:       next,
	})
	if err != nil {
		return
	}

	r.mu.Lock()
	if r.session == curSession {
		r.activeFormat = next
		r.lastRawBase64 = ""
	}
	r.mu.Unlock()
}

func (r *captureRunner) resetFormatForLifecycle() ScreencastFormat {
	drainFormatChanges(r.opts.FormatChanges)

	r.mu.Lock()
	base := r.opts.Format
	r.activeFormat = base
	r.mu.Unlock()

	if r.opts.OnFormatReset != nil {
		r.opts.OnFormatReset(base)
	}
	return base
}
