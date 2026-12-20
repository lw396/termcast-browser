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
	"math"
	"sync"
	"time"
)

const (
	defaultScreencastFormat  = "jpeg"
	defaultScreencastQuality = 85
	defaultEveryNthFrame     = 1
	defaultFallbackDelay     = 150 * time.Millisecond
	viewportMatchTolerancePx = 2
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

type frameDims struct {
	width  int
	height int
}

type rawScreencastFrame struct {
	sessionID  string
	gen        uint64
	dataBase64 string
	meta       frameDims
	timestamp  time.Duration
}

type captureSignals struct {
	focus    <-chan string
	viewport <-chan struct{}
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
	client      *Client
	mu          sync.Mutex
	session     string
	gen         uint64
	receivedGen uint64
	opts        CaptureOptions
	box         *latestFrameBox
	out         chan CapturedFrame
}

func (r *captureRunner) currentSession() (string, uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.session, r.gen
}

func (r *captureRunner) currentSessionID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.session
}

func (r *captureRunner) swapSession(next string) (string, uint64) {
	r.mu.Lock()
	prev := r.session
	r.session = next
	r.gen++
	gen := r.gen
	r.mu.Unlock()
	return prev, gen
}

func (r *captureRunner) bumpGeneration() uint64 {
	r.mu.Lock()
	r.gen++
	gen := r.gen
	r.mu.Unlock()
	return gen
}

func (r *captureRunner) markReceived(sessionID string, gen uint64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.session != sessionID || r.gen != gen {
		return false
	}
	r.receivedGen = gen
	return true
}

func (r *captureRunner) markFallbackReceived(sessionID string, gen uint64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.session != sessionID || r.gen != gen || r.receivedGen == gen {
		return false
	}
	r.receivedGen = gen
	return true
}

func (r *captureRunner) isCurrentReceived() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.receivedGen == r.gen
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
		client:  c,
		session: sessionID,
		gen:     1,
		opts:    normalizeCaptureOptions(opts),
		box:     newLatestFrameBox(),
		out:     make(chan CapturedFrame, 1),
	}

	unsub := c.subscribe("Page.screencastFrame", runner.handleEvent)
	focusCh, unsubFocus := c.watchFocus()
	viewportCh, unsubViewport := c.watchViewport()
	if err := c.startScreencastCommand(ctx, sessionID, runner.opts); err != nil {
		unsubViewport()
		unsubFocus()
		unsub()
		return nil, err
	}

	captureCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { runner.decodeLoop(captureCtx) })
	wg.Go(func() {
		runner.focusAndFallbackLoop(captureCtx, captureSignals{
			focus:    focusCh,
			viewport: viewportCh,
		})
	})

	go func() {
		select {
		case <-ctx.Done():
		case <-c.done:
		}
		cancel()
		unsubViewport()
		unsubFocus()
		unsub()
		c.stopScreencastBestEffort(runner.currentSessionID())
		wg.Wait()
		close(runner.out)
	}()

	return runner.out, nil
}

func (r *captureRunner) handleEvent(evt cdpEvent) {
	curSession, curGen := r.currentSession()
	if evt.sessionID != curSession {
		return
	}

	var payload struct {
		Data      string `json:"data"`
		SessionID int64  `json:"sessionId"`
		Metadata  struct {
			DeviceWidth  float64 `json:"deviceWidth"`
			DeviceHeight float64 `json:"deviceHeight"`
			Timestamp    float64 `json:"timestamp"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(evt.params, &payload); err != nil {
		return
	}

	// Ack before any base64 or image decoding so Chromium can pipeline the next frame immediately.
	ackCtx, cancel := context.WithTimeout(context.Background(), cdpAckTimeout)
	_ = r.client.sendAsync(ackCtx, cdpRequest{
		Method:    "Page.screencastFrameAck",
		SessionID: curSession,
		Params:    map[string]any{"sessionId": payload.SessionID},
	})
	cancel()

	meta := frameDims{
		width:  int(math.Round(payload.Metadata.DeviceWidth)),
		height: int(math.Round(payload.Metadata.DeviceHeight)),
	}
	ts := time.Duration(payload.Metadata.Timestamp * float64(time.Second))
	if ts <= 0 {
		ts = time.Duration(time.Now().UnixNano())
	}
	r.box.put(rawScreencastFrame{
		sessionID:  curSession,
		gen:        curGen,
		dataBase64: payload.Data,
		meta:       meta,
		timestamp:  ts,
	})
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
			curSession, curGen := r.currentSession()
			if raw.sessionID != curSession || raw.gen != curGen {
				continue
			}
			frame, err := decodeBase64Frame(raw.dataBase64, raw.timestamp)
			if err != nil || r.isStaleFrame(raw, frame) {
				continue
			}
			if !r.markReceived(raw.sessionID, raw.gen) {
				continue
			}
			if raw.meta.width > 0 && raw.meta.height > 0 {
				r.client.updateSessionMetrics(raw.sessionID, raw.meta.width, raw.meta.height)
			}
			publishLatestFrame(r.out, frame)
		}
	}
}

func (r *captureRunner) isStaleFrame(raw rawScreencastFrame, frame CapturedFrame) bool {
	got := frameDims{width: frame.Width, height: frame.Height}
	if expW, expH := r.client.expectedUserViewport(raw.sessionID); expW > 0 && expH > 0 {
		exp := frameDims{width: expW, height: expH}
		if raw.meta.width > 0 && raw.meta.height > 0 && !dimsNear(raw.meta, exp) {
			return true
		}
		if r.opts.MaxWidth == 0 && r.opts.MaxHeight == 0 && !dimsNear(got, exp) {
			return true
		}
	}
	if raw.meta.width <= 0 || raw.meta.height <= 0 {
		return false
	}
	return !dimsNear(got, expectedScreencastDims(raw.meta, r.opts))
}

func expectedScreencastDims(meta frameDims, opts CaptureOptions) frameDims {
	if opts.MaxWidth <= 0 && opts.MaxHeight <= 0 {
		return meta
	}
	scale := 1.0
	if opts.MaxWidth > 0 && meta.width > opts.MaxWidth {
		scale = min(scale, float64(opts.MaxWidth)/float64(meta.width))
	}
	if opts.MaxHeight > 0 && meta.height > opts.MaxHeight {
		scale = min(scale, float64(opts.MaxHeight)/float64(meta.height))
	}
	return frameDims{
		width:  max(1, int(math.Round(float64(meta.width)*scale))),
		height: max(1, int(math.Round(float64(meta.height)*scale))),
	}
}

func dimsNear(got, want frameDims) bool {
	dw := got.width - want.width
	if dw < 0 {
		dw = -dw
	}
	dh := got.height - want.height
	if dh < 0 {
		dh = -dh
	}
	return dw <= viewportMatchTolerancePx && dh <= viewportMatchTolerancePx
}

func (r *captureRunner) focusAndFallbackLoop(ctx context.Context, sig captureSignals) {
	timer := time.NewTimer(r.opts.FirstFrameFallback)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-r.client.done:
			return
		case nextSession := <-sig.focus:
			if nextSession == "" || nextSession == r.currentSessionID() {
				continue
			}
			prevSession, _ := r.swapSession(nextSession)
			r.client.stopScreencastBestEffort(prevSession)
			_ = r.client.startScreencastCommand(ctx, nextSession, r.opts)
			timer.Reset(r.opts.FirstFrameFallback)
		case <-sig.viewport:
			r.bumpGeneration()
			timer.Reset(r.opts.FirstFrameFallback)
		case <-timer.C:
			if r.isCurrentReceived() {
				continue
			}
			sessionID, gen := r.currentSession()
			frame, err := r.client.captureScreenshotForSession(ctx, sessionID)
			if err != nil || !r.markFallbackReceived(sessionID, gen) {
				continue
			}
			publishLatestFrame(r.out, frame)
		}
	}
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
