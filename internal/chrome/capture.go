package chrome

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	json "encoding/json/v2"
	"fmt"
	"image"
	"image/draw"
	_ "image/jpeg"
	_ "image/png"
	"math"
	"sync"
	"time"
)

type ScreencastFormat string

const (
	ScreencastFormatJPEG ScreencastFormat = "jpeg"
	ScreencastFormatPNG  ScreencastFormat = "png"

	defaultScreencastFormat   = ScreencastFormatJPEG
	defaultScreencastQuality  = 92
	defaultEveryNthFrame      = 1
	defaultFallbackDelay      = 150 * time.Millisecond
	fallbackScreenshotTimeout = 2 * time.Second
	cdpShutdownGrace          = 1 * time.Second
	viewportMatchTolerancePx  = 2
)

type CapturedFrame struct {
	Width        int
	Height       int
	Data         []byte
	PNG          []byte
	SourceFormat ScreencastFormat
	Timestamp    time.Duration
	CapturedAt   time.Time
}

type CaptureOptions struct {
	FirstFrameFallback time.Duration
	HiDPISettleDelay   time.Duration
	HiDPIBurstWindow   time.Duration
	IdleLossless       bool
	IdleLosslessDelay  time.Duration
	MinFrameInterval   time.Duration
	AnchorRequests     <-chan struct{}
	Format             ScreencastFormat
	FormatChanges      <-chan ScreencastFormat
	OnFormatReset      func(ScreencastFormat)
}

type rawScreencastFrame struct {
	sessionID  string
	gen        uint64
	dataBase64 string
	meta       pageMetrics
	timestamp  time.Duration
	receivedAt time.Time
}

type captureSignals struct {
	focus       <-chan string
	viewport    <-chan struct{}
	pace        <-chan struct{}
	motionScale <-chan struct{}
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
	client           *Client
	mu               sync.Mutex
	session          string
	gen              uint64
	receivedGen      uint64
	frameSeq         uint64
	settled          bool
	settledSession   string
	settledGen       uint64
	burstPending     bool
	lastRawSession   string
	lastRawGen       uint64
	lastRawBase64    string
	lastFrameSession string
	lastFrameGen     uint64
	lastFrameW       int
	lastFrameH       int
	lastFrameData    []byte
	activeFormat     ScreencastFormat
	opts             CaptureOptions
	ackPacer         *ackPacer
	box              *latestFrameBox
	settleCh         chan settleTarget
	out              chan CapturedFrame
	wg               sync.WaitGroup
}

func (r *captureRunner) currentSession() (string, uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.session, r.gen
}

func (r *captureRunner) swapSession(next string) string {
	r.mu.Lock()
	prev := r.session
	r.session = next
	r.gen++
	r.settled = false
	r.burstPending = false
	r.lastRawBase64 = ""
	r.lastFrameData = nil
	drainChannel(r.out)
	r.mu.Unlock()
	if r.ackPacer != nil {
		r.ackPacer.reset()
	}
	return prev
}

func (r *captureRunner) bumpGeneration() {
	r.mu.Lock()
	r.gen++
	r.settled = false
	r.burstPending = false
	r.lastRawBase64 = ""
	r.lastFrameData = nil
	drainChannel(r.out)
	r.mu.Unlock()
	if r.ackPacer != nil {
		r.ackPacer.reset()
	}
}

func (r *captureRunner) markReceived(sessionID string, gen uint64) (uint64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.session != sessionID || r.gen != gen {
		return 0, false
	}
	r.receivedGen = gen
	r.frameSeq++
	return r.frameSeq, true
}

func (r *captureRunner) isCurrentReceived() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.receivedGen == r.gen
}

func (c *Client) CaptureScreenshot(ctx context.Context) (CapturedFrame, error) {
	sessionID, err := c.requireFocusedSession()
	if err != nil {
		return CapturedFrame{}, err
	}
	return c.captureScreenshotForSession(ctx, sessionID)
}

func (c *Client) captureScreenshotBase64(ctx context.Context, sessionID string) (string, error) {
	raw, err := c.call(ctx, cdpRequest{
		Method:    "Page.captureScreenshot",
		SessionID: sessionID,
		Params:    map[string]any{"format": "png"},
	})
	if err != nil {
		return "", err
	}

	var result struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return "", fmt.Errorf("chrome: decode screenshot response: %w", err)
	}
	return result.Data, nil
}

func (c *Client) captureScreenshotForSession(ctx context.Context, sessionID string) (CapturedFrame, error) {
	startedAt := time.Now()
	data, err := c.captureScreenshotBase64(ctx, sessionID)
	if err != nil {
		return CapturedFrame{}, err
	}
	frame, err := decodeBase64Frame(data, time.Duration(time.Now().UnixNano()))
	if err != nil {
		return CapturedFrame{}, err
	}
	frame.CapturedAt = startedAt
	return frame, nil
}

func (c *Client) captureScreenshotWithMode(ctx context.Context, sessionID string, losslessPNG bool) (CapturedFrame, error) {
	if losslessPNG {
		return c.captureScreenshotPNGForSession(ctx, sessionID)
	}
	return c.captureScreenshotForSession(ctx, sessionID)
}

func (c *Client) StartCapture(ctx context.Context) (<-chan CapturedFrame, error) {
	return c.StartCaptureWithOptions(ctx, CaptureOptions{})
}

func (c *Client) StartCaptureWithOptions(ctx context.Context, opts CaptureOptions) (<-chan CapturedFrame, error) {
	sessionID, err := c.requireFocusedSession()
	if err != nil {
		return nil, err
	}

	normOpts := normalizeCaptureOptions(opts)
	runner := &captureRunner{
		client:       c,
		session:      sessionID,
		gen:          1,
		activeFormat: normOpts.Format,
		opts:         normOpts,
		box:      newLatestFrameBox(),
		settleCh: make(chan settleTarget, 1),
		out:      make(chan CapturedFrame, 1),
	}
	runner.ackPacer = newAckPacer(ackPacerConfig{
		intervalFn: runner.effectiveFrameInterval,
		send:       runner.sendScreencastAck,
	})

	unsub := c.subscribe("Page.screencastFrame", runner.handleEvent)
	focusCh, unsubFocus := c.watchFocus()
	viewportCh, unsubViewport := c.watchViewport()
	paceCh, unsubPace := c.watchCapturePace()
	scaleCh, unsubScale := c.watchMotionScale()
	if err := c.startScreencastCommand(ctx, sessionID, runner.opts.Format); err != nil {
		unsubScale()
		unsubPace()
		unsubViewport()
		unsubFocus()
		unsub()
		return nil, err
	}

	captureCtx, cancel := context.WithCancel(ctx)
	if normOpts.MinFrameInterval > 0 {
		runner.wg.Go(func() { runner.ackPacer.run(captureCtx) })
	}
	runner.wg.Go(func() { runner.decodeLoop(captureCtx) })
	runner.wg.Go(func() {
		runner.focusAndFallbackLoop(captureCtx, captureSignals{
			focus:       focusCh,
			viewport:    viewportCh,
			pace:        paceCh,
			motionScale: scaleCh,
		})
	})

	go func() {
		select {
		case <-ctx.Done():
		case <-c.done:
		}
		cancel()
		unsubScale()
		unsubPace()
		unsubViewport()
		unsubFocus()
		unsub()
		lastSession, _ := runner.currentSession()
		c.stopScreencastBestEffort(lastSession)
		runner.wg.Wait()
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

	// Pace screencast acks to the target frame interval while sending idle/first frames immediately.
	r.ackPacer.enqueue(screencastAck{sessionID: curSession, frameID: payload.SessionID})

	meta := pageMetrics{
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
		receivedAt: time.Now(),
	})
}

func (r *captureRunner) decodeLoop(ctx context.Context) {
	var (
		lastDecoded time.Time
		paceTimer   *time.Timer
	)
	if r.opts.MinFrameInterval > 0 {
		paceTimer = time.NewTimer(time.Hour)
		paceTimer.Stop()
		defer stopTimer(paceTimer)
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-r.client.done:
			return
		case <-r.box.notify:
			if !r.waitDecodePace(ctx, paceTimer, lastDecoded) {
				return
			}
			raw, ok := r.box.take()
			if !ok {
				continue
			}
			curSession, curGen := r.currentSession()
			if raw.sessionID != curSession || raw.gen != curGen {
				continue
			}
			if r.isDuplicateRawBase64(raw.sessionID, raw.gen, raw.dataBase64) {
				continue
			}
			lastDecoded = time.Now()
			frame, err := decodeBase64Frame(raw.dataBase64, raw.timestamp)
			if err != nil || r.isStaleFrame(raw, frame) {
				continue
			}
			r.recordRawBase64(raw.sessionID, raw.gen, raw.dataBase64)
			frame.CapturedAt = raw.receivedAt
			if r.isDuplicateScreencast(raw.sessionID, raw.gen, frame) {
				continue
			}
			seq, ok := r.markReceived(raw.sessionID, raw.gen)
			if !ok {
				continue
			}
			if raw.meta.width > 0 && raw.meta.height > 0 {
				r.client.updateSessionMetrics(raw.sessionID, raw.meta.width, raw.meta.height)
			}
			ref := screencastFrameRef{sessionID: raw.sessionID, gen: raw.gen, seq: seq}
			if r.handleScreencastSettle(ref, frame) {
				r.publishMotionIfCurrent(ref, frame)
			}
		}
	}
}

func (r *captureRunner) waitDecodePace(ctx context.Context, timer *time.Timer, lastDecoded time.Time) bool {
	if timer == nil || lastDecoded.IsZero() {
		return true
	}
	now := time.Now()
	wait := r.effectiveFrameInterval(now) - now.Sub(lastDecoded)
	if wait <= 0 {
		return true
	}
	stopTimer(timer)
	timer.Reset(wait)
	select {
	case <-ctx.Done():
		return false
	case <-r.client.done:
		return false
	case <-timer.C:
		return true
	}
}

func (r *captureRunner) isStaleFrame(raw rawScreencastFrame, frame CapturedFrame) bool {
	got := pageMetrics{width: frame.Width, height: frame.Height}
	if exp := r.client.expectedUserViewport(raw.sessionID); exp.css.width > 0 && exp.css.height > 0 {
		if raw.meta.width > 0 && raw.meta.height > 0 && !dimsNear(raw.meta, exp.css) {
			return true
		}
		// Screencast frames arrive at physical pixels (css*dpr), CSS pixels, or active scaled motion bounds.
		return !r.client.matchesMotionBounds(exp, got)
	}
	if raw.meta.width <= 0 || raw.meta.height <= 0 {
		return false
	}
	if dimsNear(got, raw.meta) {
		return false
	}
	return !dimsUniformlyScaled(got, raw.meta)
}

func dimsUniformlyScaled(got, meta pageMetrics) bool {
	if got.width <= 0 || got.height <= 0 || meta.width <= 0 || meta.height <= 0 {
		return false
	}
	sx := float64(got.width) / float64(meta.width)
	sy := float64(got.height) / float64(meta.height)
	return sx >= 0.5 && sx <= 4.0 && math.Abs(sx-sy) <= 0.05
}

func dimsNear(got, want pageMetrics) bool {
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
	settle := newSettleLoopState()
	defer settle.stop()

	var fallbackCancel context.CancelFunc
	cancelFallback := func() {
		if fallbackCancel != nil {
			fallbackCancel()
			fallbackCancel = nil
		}
	}
	defer cancelFallback()

	var anchorCancel context.CancelFunc
	cancelAnchor := func() {
		if anchorCancel != nil {
			anchorCancel()
			anchorCancel = nil
		}
	}
	defer cancelAnchor()

	formatChanges := r.opts.FormatChanges
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.client.done:
			return
		case nextSession := <-sig.focus:
			curSession, _ := r.currentSession()
			if nextSession == "" || nextSession == curSession {
				continue
			}
			cancelFallback()
			cancelAnchor()
			settle.stop()
			prevSession := r.swapSession(nextSession)
			baseFormat := r.resetFormatForLifecycle()
			r.client.stopScreencastBestEffort(prevSession)
			startCtx, startCancel := context.WithTimeout(ctx, cdpOpTimeout)
			_ = r.client.startScreencastCommand(startCtx, nextSession, baseFormat)
			startCancel()
			timer.Reset(r.opts.FirstFrameFallback)
		case <-sig.viewport:
			cancelFallback()
			cancelAnchor()
			settle.stop()
			r.bumpGeneration()
			baseFormat := r.resetFormatForLifecycle()
			curSession, _ := r.currentSession()
			r.client.stopScreencastBestEffort(curSession)
			startCtx, startCancel := context.WithTimeout(ctx, cdpOpTimeout)
			_ = r.client.startScreencastCommand(startCtx, curSession, baseFormat)
			startCancel()
			timer.Reset(r.opts.FirstFrameFallback)
		case nextFormat, ok := <-formatChanges:
			if !ok {
				formatChanges = nil
				continue
			}
			r.applyFormatChange(ctx, nextFormat)
		case <-sig.pace:
			r.ackPacer.wake()
		case <-sig.motionScale:
			r.applyMotionScale(ctx)
		case target := <-r.settleCh:
			settle.schedule(target)
		case <-r.opts.AnchorRequests:
			if !r.opts.IdleLossless {
				continue
			}
			cancelAnchor()
			sessionID, gen := r.currentSession()
			shotCtx, cancel := context.WithTimeout(ctx, fallbackScreenshotTimeout)
			anchorCancel = cancel
			r.wg.Go(func() { r.runAnchorScreenshot(shotCtx, cancel, sessionID, gen) })
		case <-settle.timer.C:
			if !settle.active {
				continue
			}
			target := settle.target
			settle.stop()
			shotCtx, cancel := context.WithTimeout(ctx, fallbackScreenshotTimeout)
			settle.cancel = cancel
			r.wg.Go(func() { r.runSettleScreenshot(shotCtx, cancel, target) })
		case <-timer.C:
			if r.isCurrentReceived() {
				continue
			}
			cancelFallback()
			sessionID, gen := r.currentSession()
			shotCtx, cancel := context.WithTimeout(ctx, fallbackScreenshotTimeout)
			fallbackCancel = cancel
			r.wg.Go(func() { r.runFallbackScreenshot(shotCtx, cancel, sessionID, gen) })
		}
	}
}

func (r *captureRunner) runFallbackScreenshot(ctx context.Context, cancel context.CancelFunc, sessionID string, gen uint64) {
	defer cancel()
	frame, err := r.client.captureScreenshotWithMode(ctx, sessionID, r.opts.IdleLossless)
	if err != nil {
		return
	}
	r.publishFallbackIfCurrent(sessionID, gen, frame)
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

func normalizeCaptureOptions(opts CaptureOptions) CaptureOptions {
	opts.FirstFrameFallback = cmp.Or(opts.FirstFrameFallback, defaultFallbackDelay)
	opts.HiDPISettleDelay = cmp.Or(opts.HiDPISettleDelay, defaultHiDPISettleDelay)
	opts.HiDPIBurstWindow = cmp.Or(opts.HiDPIBurstWindow, defaultHiDPIBurstWindow)
	opts.IdleLosslessDelay = cmp.Or(opts.IdleLosslessDelay, defaultIdleLosslessDelay)
	if opts.MinFrameInterval == 0 {
		opts.MinFrameInterval = defaultMinFrameInterval
	}
	opts.Format = cmp.Or(opts.Format, defaultScreencastFormat)
	return opts
}

func decodeBase64Frame(encoded string, ts time.Duration) (CapturedFrame, error) {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return CapturedFrame{}, fmt.Errorf("chrome: decode base64 frame: %w", err)
	}
	img, format, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return CapturedFrame{}, fmt.Errorf("chrome: decode image frame: %w", err)
	}
	rgba := imageToRGBA(img)
	bounds := rgba.Bounds()
	return CapturedFrame{
		Width:        bounds.Dx(),
		Height:       bounds.Dy(),
		Data:         rgba.Pix,
		SourceFormat: parseDecodedScreencastFormat(format),
		Timestamp:    ts,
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
