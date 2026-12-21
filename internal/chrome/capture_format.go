package chrome

import (
	"cmp"
	"context"
)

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

	r.client.stopScreencastBestEffort(curSession)
	startCtx, cancel := context.WithTimeout(ctx, cdpOpTimeout)
	err := r.client.startScreencastCommand(startCtx, curSession, next)
	cancel()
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
