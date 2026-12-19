package chrome

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"image"
	"image/draw"
	_ "image/jpeg"
	_ "image/png"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultScreencastFormat  = "jpeg"
	defaultScreencastQuality = 85
	defaultEveryNthFrame     = 1
	defaultFallbackDelay     = 150 * time.Millisecond
)

type CapturedFrame struct {
	Width     int
	Height    int
	Format    string
	Data      []byte
	Timestamp time.Duration
}

type CaptureOptions struct {
	Format             string
	Quality            int
	MaxWidth           int
	MaxHeight          int
	EveryNthFrame      int
	FirstFrameFallback time.Duration
}

type rawScreencastFrame struct {
	dataBase64 string
	timestamp  time.Duration
}

type latestFrameBox struct {
	mu     sync.Mutex
	has    bool
	latest rawScreencastFrame
	notify chan struct{}
}

func newLatestFrameBox() *latestFrameBox {
	return &latestFrameBox{notify: make(chan struct{}, 1)}
}

func (b *latestFrameBox) put(frame rawScreencastFrame) {
	b.mu.Lock()
	b.latest = frame
	b.has = true
	b.mu.Unlock()

	select {
	case b.notify <- struct{}{}:
	default:
	}
}

func (b *latestFrameBox) take() (rawScreencastFrame, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.has {
		return rawScreencastFrame{}, false
	}
	f := b.latest
	b.has = false
	b.latest = rawScreencastFrame{}
	return f, true
}

type captureRunner struct {
	client    *Client
	sessionID string
	opts      CaptureOptions
	box       *latestFrameBox
	out       chan CapturedFrame
	received  atomic.Bool
}

func (c *Client) StartCapture(ctx context.Context) (<-chan CapturedFrame, error) {
	return c.StartCaptureWithOptions(ctx, CaptureOptions{})
}

func (c *Client) StartCaptureWithOptions(ctx context.Context, opts CaptureOptions) (<-chan CapturedFrame, error) {
	sessionID := c.focusedSessionID()
	if sessionID == "" {
		return nil, errors.New("chrome: no focused page attached")
	}

	runner := &captureRunner{
		client:    c,
		sessionID: sessionID,
		opts:      normalizeCaptureOptions(opts),
		box:       newLatestFrameBox(),
		out:       make(chan CapturedFrame, 1),
	}

	unsub := c.subscribe("Page.screencastFrame", runner.handleEvent)
	if err := c.startScreencastCommand(ctx, sessionID, runner.opts); err != nil {
		unsub()
		return nil, err
	}

	captureCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { runner.decodeLoop(captureCtx) })
	wg.Go(func() { runner.firstFrameFallback(captureCtx) })

	go func() {
		select {
		case <-ctx.Done():
		case <-c.done:
		}
		cancel()
		unsub()
		c.stopScreencastBestEffort(sessionID)
		wg.Wait()
		close(runner.out)
	}()

	return runner.out, nil
}

func (r *captureRunner) handleEvent(evt cdpEvent) {
	if evt.sessionID != r.sessionID {
		return
	}

	var payload struct {
		Data      string `json:"data"`
		SessionID int64  `json:"sessionId"`
		Metadata  struct {
			Timestamp float64 `json:"timestamp"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(evt.params, &payload); err != nil {
		return
	}

	// Ack before any base64 or image decoding so Chromium can pipeline the next frame immediately.
	ackCtx, cancel := context.WithTimeout(context.Background(), cdpAckTimeout)
	_ = r.client.sendAsync(ackCtx, cdpRequest{
		Method:    "Page.screencastFrameAck",
		SessionID: r.sessionID,
		Params:    map[string]any{"sessionId": payload.SessionID},
	})
	cancel()

	r.received.Store(true)
	ts := time.Duration(payload.Metadata.Timestamp * float64(time.Second))
	if ts <= 0 {
		ts = time.Duration(time.Now().UnixNano())
	}
	r.box.put(rawScreencastFrame{dataBase64: payload.Data, timestamp: ts})
}

func (r *captureRunner) decodeLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.client.done:
			return
		case <-r.box.notify:
			raw, ok := r.box.take()
			if !ok {
				continue
			}
			frame, err := decodeBase64Frame(raw.dataBase64, raw.timestamp)
			if err != nil {
				continue
			}
			publishLatestFrame(r.out, frame)
		}
	}
}

func (r *captureRunner) firstFrameFallback(ctx context.Context) {
	timer := time.NewTimer(r.opts.FirstFrameFallback)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return
	case <-r.client.done:
		return
	case <-timer.C:
	}

	if r.received.Load() {
		return
	}
	frame, err := r.client.CaptureScreenshot(ctx)
	if err != nil || r.received.Load() {
		return
	}
	publishLatestFrame(r.out, frame)
}

func (c *Client) startScreencastCommand(ctx context.Context, sessionID string, opts CaptureOptions) error {
	params := map[string]any{
		"format":        opts.Format,
		"quality":       opts.Quality,
		"everyNthFrame": opts.EveryNthFrame,
	}
	if opts.MaxWidth > 0 {
		params["maxWidth"] = opts.MaxWidth
	}
	if opts.MaxHeight > 0 {
		params["maxHeight"] = opts.MaxHeight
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

func publishLatestFrame(out chan CapturedFrame, frame CapturedFrame) {
	for {
		select {
		case out <- frame:
			return
		default:
			select {
			case <-out:
			default:
			}
		}
	}
}

func normalizeCaptureOptions(opts CaptureOptions) CaptureOptions {
	opts.Format = cmp.Or(opts.Format, defaultScreencastFormat)
	opts.Quality = cmp.Or(opts.Quality, defaultScreencastQuality)
	opts.EveryNthFrame = cmp.Or(opts.EveryNthFrame, defaultEveryNthFrame)
	opts.FirstFrameFallback = cmp.Or(opts.FirstFrameFallback, defaultFallbackDelay)
	return opts
}

func decodeBase64Frame(encoded string, ts time.Duration) (CapturedFrame, error) {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return CapturedFrame{}, fmt.Errorf("chrome: decode base64 frame: %w", err)
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return CapturedFrame{}, fmt.Errorf("chrome: decode image frame: %w", err)
	}
	rgba := imageToRGBA(img)
	bounds := rgba.Bounds()
	return CapturedFrame{
		Width:     bounds.Dx(),
		Height:    bounds.Dy(),
		Format:    "rgba",
		Data:      rgba.Pix,
		Timestamp: ts,
	}, nil
}

func imageToRGBA(src image.Image) *image.RGBA {
	if rgba, ok := src.(*image.RGBA); ok && rgba.Stride == rgba.Bounds().Dx()*4 {
		return rgba
	}
	bounds := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, bounds.Dx(), bounds.Dy()))
	draw.Draw(dst, dst.Bounds(), src, bounds.Min, draw.Src)
	return dst
}
