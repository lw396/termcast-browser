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
	MotionScaled bool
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

	runner := c.newCaptureRunner(sessionID, normalizeCaptureOptions(opts))
	subs := c.subscribeCaptureSignals(runner)
	if err := c.startScreencastCommand(ctx, sessionID, runner.opts.Format); err != nil {
		subs.closeAll()
		return nil, err
	}

	runner.launch(ctx, subs)
	return runner.out, nil
}

type captureSubscriptions struct {
	signals  captureSignals
	closeAll func()
}

func (c *Client) newCaptureRunner(sessionID string, opts CaptureOptions) *captureRunner {
	runner := &captureRunner{
		client:       c,
		session:      sessionID,
		gen:          1,
		activeFormat: opts.Format,
		opts:         opts,
		box:          newLatestFrameBox(),
		settleCh:     make(chan settleTarget, 1),
		out:          make(chan CapturedFrame, 1),
	}
	runner.ackPacer = newAckPacer(ackPacerConfig{
		intervalFn: runner.effectiveFrameInterval,
		send:       runner.sendScreencastAck,
	})
	return runner
}

func (c *Client) subscribeCaptureSignals(runner *captureRunner) captureSubscriptions {
	unsub := c.subscribe("Page.screencastFrame", runner.handleEvent)
	focusCh, unsubFocus := c.watchFocus()
	viewportCh, unsubViewport := c.watchViewport()
	paceCh, unsubPace := c.watchCapturePace()
	scaleCh, unsubScale := c.watchMotionScale()
	return captureSubscriptions{
		signals: captureSignals{
			focus:       focusCh,
			viewport:    viewportCh,
			pace:        paceCh,
			motionScale: scaleCh,
		},
		closeAll: func() {
			unsubScale()
			unsubPace()
			unsubViewport()
			unsubFocus()
			unsub()
		},
	}
}

func (r *captureRunner) launch(ctx context.Context, subs captureSubscriptions) {
	captureCtx, cancel := context.WithCancel(ctx)
	if r.opts.MinFrameInterval > 0 {
		r.wg.Go(func() { r.ackPacer.run(captureCtx) })
	}
	r.wg.Go(func() { r.decodeLoop(captureCtx) })
	r.wg.Go(func() { r.focusAndFallbackLoop(captureCtx, subs.signals) })

	go func() {
		select {
		case <-ctx.Done():
		case <-r.client.done:
		}
		cancel()
		subs.closeAll()
		lastSession, _ := r.currentSession()
		r.client.stopScreencastBestEffort(lastSession)
		r.wg.Wait()
		close(r.out)
	}()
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
			if r.processRawFrame(raw) {
				lastDecoded = time.Now()
			}
		}
	}
}

func (r *captureRunner) processRawFrame(raw rawScreencastFrame) bool {
	curSession, curGen := r.currentSession()
	if raw.sessionID != curSession || raw.gen != curGen {
		return false
	}
	if r.isDuplicateRawBase64(raw.sessionID, raw.gen, raw.dataBase64) {
		return false
	}
	frame, err := decodeBase64Frame(raw.dataBase64, raw.timestamp)
	if err != nil || r.isStaleFrame(raw, frame) {
		return true
	}
	r.recordRawBase64(raw.sessionID, raw.gen, raw.dataBase64)
	frame.CapturedAt = raw.receivedAt
	exp := r.client.expectedUserViewport(raw.sessionID)
	frame.MotionScaled = r.client.isMotionScaledFrame(exp, pageMetrics{width: frame.Width, height: frame.Height})
	if r.isDuplicateScreencast(raw.sessionID, raw.gen, frame) {
		return true
	}
	seq, ok := r.markReceived(raw.sessionID, raw.gen)
	if !ok {
		return true
	}
	if raw.meta.width > 0 && raw.meta.height > 0 {
		r.client.updateSessionMetrics(raw.sessionID, raw.meta.width, raw.meta.height)
	}
	ref := screencastFrameRef{sessionID: raw.sessionID, gen: raw.gen, seq: seq}
	if r.handleScreencastSettle(ref, frame) {
		r.publishMotionIfCurrent(ref, frame)
	}
	return true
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
