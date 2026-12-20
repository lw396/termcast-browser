package attach

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/ssh"
	"github.com/lw396/termcast-browser/internal/term"
	"github.com/lw396/termcast-browser/internal/transport"
)

const (
	defaultTerminalCols  = 80
	defaultToastDuration = 2500 * time.Millisecond
	quitHintToastText    = "Ctrl+Q to quit"
)

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

var ErrNotImplemented = errors.New("attach: not implemented")

type WinSizeSource interface {
	Get() (term.WinSize, error)
	Watch(ctx context.Context) (<-chan term.WinSize, error)
}

type fdProvider interface {
	Fd() uintptr
}

type ttyWinSizeSource struct {
	fd uintptr
}

func (s ttyWinSizeSource) Get() (term.WinSize, error) {
	return term.GetWinSize(s.fd)
}

func (s ttyWinSizeSource) Watch(ctx context.Context) (<-chan term.WinSize, error) {
	return term.WatchResize(ctx, s.fd)
}

type Config struct {
	Host       string
	SSHBin     string
	RemoteBin  string
	SocketPath string
	Codec      media.Codec
	Viewport   protocol.Viewport
	FFmpegBin  string
	Stdin      io.Reader
	Stdout     io.Writer
	WinSize    WinSizeSource
}

type Client struct {
	cfg     Config
	sshCfg  ssh.ConnectConfig
	decoder media.Decoder
	term    *term.Terminal
	topBar  *term.TopBar

	mu          sync.Mutex
	pipe        *ssh.Pipe
	session     transport.Session
	serverHello protocol.ServerHello
}

func NewClient(cfg Config) *Client {
	cfg.SSHBin = cmp.Or(cfg.SSHBin, "ssh")
	cfg.RemoteBin = cmp.Or(cfg.RemoteBin, "termcast-browser")
	cfg.Codec = cmp.Or(cfg.Codec, media.CodecH264)

	return &Client{
		cfg: cfg,
		sshCfg: ssh.ConnectConfig{
			Host:       cfg.Host,
			SSHBin:     cfg.SSHBin,
			RemoteBin:  cfg.RemoteBin,
			SocketPath: cfg.SocketPath,
		},
	}
}

func (c *Client) Connect(ctx context.Context) (protocol.ServerHello, error) {
	pipe, err := ssh.Connect(ctx, c.sshCfg)
	if err != nil {
		return protocol.ServerHello{}, err
	}

	hello, err := c.performHandshake(ctx, pipe)
	if err != nil {
		return protocol.ServerHello{}, err
	}

	sess := transport.NewStreamSession(pipe.Stdout, pipe.Stdin, closeFunc(pipe.Close))

	c.mu.Lock()
	c.pipe = pipe
	c.session = sess
	c.serverHello = hello
	c.mu.Unlock()
	return hello, nil
}

func (c *Client) Session() transport.Session {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.session
}

func (c *Client) Run(ctx context.Context) error {
	winSrc, initialWS := c.prepareInitialViewport()
	if err := c.ensureConnected(ctx); err != nil {
		return err
	}
	if c.Session() == nil {
		return nil
	}

	out := &lockedWriter{w: cmp.Or[io.Writer](c.cfg.Stdout, os.Stdout)}
	terminal, err := term.Open(c.cfg.Stdin, out)
	if err != nil {
		return err
	}
	defer terminal.Close()

	dec, err := c.newDecoder()
	if err != nil {
		return err
	}
	defer dec.Close()

	renderer, probeRes := c.initRenderer(ctx, out)
	renderer.SetOrigin(term.TopBarRows+1, 1)
	defer renderer.Close()

	parser := term.NewInputParser()
	parser.SetWinSize(initialWS)
	parser.SetTopBarRows(term.TopBarRows)

	topBar := term.NewTopBar(out)
	topBar.SetTheme(term.NewTheme(probeRes.Colors))

	rt := &viewerRuntime{
		sess:       c.Session(),
		dec:        dec,
		renderer:   renderer,
		topBar:     topBar,
		parser:     parser,
		in:         probeRes.Input,
		prefetched: probeRes.Prefetched,
		winSrc:     winSrc,
		canvasW:    c.cfg.Viewport.Width,
		canvasH:    c.cfg.Viewport.Height,
	}
	rt.setCols(initialWS.Cols)
	return rt.run(ctx)
}

func (c *Client) ensureConnected(ctx context.Context) error {
	if c.Session() != nil {
		return nil
	}
	if _, err := c.Connect(ctx); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	return nil
}

func (c *Client) initRenderer(ctx context.Context, out io.Writer) (*term.Renderer, term.ProbeResult) {
	renderer := term.NewRenderer(out)
	res, err := renderer.Probe(ctx, c.cfg.Stdin)
	if err != nil {
		return renderer, term.ProbeResult{Input: c.cfg.Stdin}
	}
	return renderer, res
}

func (c *Client) Close() error {
	c.mu.Lock()
	sess := c.session
	pipe := c.pipe
	c.session = nil
	c.pipe = nil
	c.mu.Unlock()

	if sess != nil {
		return sess.Close()
	}
	if pipe != nil {
		return pipe.Close()
	}
	return nil
}

func (c *Client) newDecoder() (media.Decoder, error) {
	codec := media.Codec(cmp.Or(c.negotiatedCodec(), string(c.cfg.Codec)))
	return media.NewFFmpegDecoder(media.DecoderConfig{
		Codec:     codec,
		FFmpegBin: c.cfg.FFmpegBin,
	})
}

func (c *Client) prepareInitialViewport() (WinSizeSource, term.WinSize) {
	winSrc := c.resolveWinSizeSource()
	if winSrc == nil {
		return nil, term.WinSize{}
	}
	ws, err := winSrc.Get()
	if err != nil {
		return winSrc, term.WinSize{}
	}
	if c.cfg.Viewport.Width <= 0 || c.cfg.Viewport.Height <= 0 {
		c.cfg.Viewport = viewportFromWinSize(ws)
	}
	return winSrc, ws
}

func (c *Client) resolveWinSizeSource() WinSizeSource {
	if c.cfg.WinSize != nil {
		return c.cfg.WinSize
	}
	fp, ok := c.cfg.Stdin.(fdProvider)
	if !ok {
		return nil
	}
	fd := fp.Fd()
	if _, err := term.GetWinSize(fd); err != nil {
		return nil
	}
	return ttyWinSizeSource{fd: fd}
}

func viewportFromWinSize(ws term.WinSize) protocol.Viewport {
	if ws.WidthPx > 0 && ws.HeightPx > 0 {
		return protocol.Viewport{
			Width:             max(2, ws.WidthPx&^1),
			Height:            canvasHeightPx(ws),
			DeviceScaleFactor: 1,
		}
	}
	if ws.Cols > 0 && ws.Rows > 0 {
		return protocol.Viewport{
			Width:             max(2, (ws.Cols*term.DefaultCellWidthPx)&^1),
			Height:            canvasHeightPx(ws),
			DeviceScaleFactor: 1,
		}
	}
	return protocol.Viewport{}
}

func canvasHeightPx(ws term.WinSize) int {
	if ws.WidthPx > 0 && ws.HeightPx > 0 {
		if ws.Rows > term.TopBarRows {
			barPx := (ws.HeightPx * term.TopBarRows) / ws.Rows
			return max(2, (ws.HeightPx-barPx)&^1)
		}
		return max(2, ws.HeightPx&^1)
	}
	if ws.Rows > 0 {
		return max(1, ws.Rows-term.TopBarRows) * term.DefaultCellHeightPx
	}
	return 0
}

func (c *Client) negotiatedCodec() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.serverHello.Codec
}

func (c *Client) performHandshake(ctx context.Context, pipe *ssh.Pipe) (protocol.ServerHello, error) {
	stopCancel := context.AfterFunc(ctx, func() {
		_ = pipe.Close()
	})
	defer stopCancel()

	req := protocol.ClientHello{
		Version:  protocol.Version,
		Viewport: c.cfg.Viewport,
		Codecs:   preferredCodecs(c.cfg.Codec),
	}
	hello, err := transport.ClientHandshake(ctx, pipeReadWriter{pipe: pipe}, req)
	if err != nil {
		_ = pipe.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return protocol.ServerHello{}, ctxErr
		}
		if stderr := strings.TrimSpace(pipe.Stderr()); stderr != "" {
			return protocol.ServerHello{}, fmt.Errorf("handshake with %s failed: %w (ssh stderr: %s)", c.cfg.Host, err, stderr)
		}
		return protocol.ServerHello{}, fmt.Errorf("handshake with %s failed: %w", c.cfg.Host, err)
	}
	return hello, nil
}

type viewerRuntime struct {
	sess          transport.Session
	dec           media.Decoder
	renderer      *term.Renderer
	topBar        *term.TopBar
	parser        *term.InputParser
	in            io.Reader
	prefetched    []byte
	winSrc        WinSizeSource
	termCols      atomic.Int64
	exitRequested atomic.Bool

	stateMu     sync.Mutex
	canvasW     int
	canvasH     int
	focusedPage protocol.PageSummary
	lastFrame   *media.Frame
	renderMu    sync.Mutex

	toastMu      sync.Mutex
	toastTimer   *time.Timer
	toastSeq     uint64
	toastStopped bool
}

func (v *viewerRuntime) setCols(cols int) {
	if cols <= 0 {
		cols = defaultTerminalCols
	}
	v.termCols.Store(int64(cols))
}

func (v *viewerRuntime) cols() int {
	cols := int(v.termCols.Load())
	if cols <= 0 {
		return defaultTerminalCols
	}
	return cols
}

func (v *viewerRuntime) run(ctx context.Context) error {
	loopCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer v.stopToast()

	_ = v.topBar.Render(v.cols())

	videoErrCh := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Go(func() {
		err := v.renderVideoStream(loopCtx)
		videoErrCh <- err
		if err != nil {
			cancel()
		}
	})

	if v.winSrc != nil {
		wg.Go(func() { v.watchResize(loopCtx) })
	}
	if v.in != nil || len(v.prefetched) > 0 {
		wg.Go(func() { v.pumpInput(loopCtx, cancel) })
	}

	ctrlErr := v.pumpControlFromServer(loopCtx)
	cancel()
	_ = v.sess.Close()
	wg.Wait()

	if v.exitRequested.Load() {
		return nil
	}
	if videoErr := <-videoErrCh; videoErr != nil && !isExpectedClose(ctx, videoErr) {
		return videoErr
	}
	if isExpectedClose(ctx, ctrlErr) {
		return nil
	}
	return ctrlErr
}

func (v *viewerRuntime) pumpControlFromServer(ctx context.Context) error {
	for {
		msg, err := v.sess.RecvControl(ctx)
		if err != nil {
			return err
		}
		if msg.Type == protocol.MessageTypeWorkspaceState && msg.WorkspaceState != nil {
			v.applyWorkspaceState(*msg.WorkspaceState)
		}
	}
}

func (v *viewerRuntime) applyWorkspaceState(state protocol.WorkspaceState) {
	v.topBar.SetState(state)
	_ = v.topBar.Render(v.cols())

	var nextFocused protocol.PageSummary
	for _, p := range state.Pages {
		if p.PageID == state.FocusedPageID {
			nextFocused = p
			break
		}
	}

	v.stateMu.Lock()
	if v.focusedPage.PageID != nextFocused.PageID {
		v.lastFrame = nil
	}
	v.focusedPage = nextFocused
	srcW, srcH := 0, 0
	if v.lastFrame != nil {
		srcW, srcH = v.lastFrame.Width, v.lastFrame.Height
	}
	tr := v.currentTransformLocked(srcW, srcH)
	v.stateMu.Unlock()

	v.parser.SetCanvasTransform(tr)
}

func (v *viewerRuntime) currentTransformLocked(srcW, srcH int) term.CanvasTransform {
	if v.focusedPage.Kind != protocol.WorkspaceAgent || v.canvasW <= 0 || v.canvasH <= 0 {
		return term.CanvasTransform{}
	}
	fw := cmp.Or(srcW, v.focusedPage.Width)
	fh := cmp.Or(srcH, v.focusedPage.Height)
	if fw <= 0 || fh <= 0 {
		return term.CanvasTransform{}
	}
	return term.ComputeAspectFit(term.AspectFitInput{
		SrcW:    fw,
		SrcH:    fh,
		CanvasW: v.canvasW,
		CanvasH: v.canvasH,
		PageW:   cmp.Or(v.focusedPage.Width, fw),
		PageH:   cmp.Or(v.focusedPage.Height, fh),
	})
}

func (v *viewerRuntime) watchResize(ctx context.Context) {
	ch, err := v.winSrc.Watch(ctx)
	if err != nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case ws, ok := <-ch:
			if !ok {
				return
			}
			v.setCols(ws.Cols)
			v.parser.SetWinSize(ws)
			_ = v.topBar.Render(v.cols())
			vp := viewportFromWinSize(ws)
			if vp.Width <= 0 || vp.Height <= 0 {
				continue
			}
			v.handleCanvasResize(vp)
			_ = v.sess.SendControl(ctx, protocol.ControlMessage{
				Type: protocol.MessageTypeResize,
				Resize: &protocol.ResizeEvent{
					Width:             vp.Width,
					Height:            vp.Height,
					DeviceScaleFactor: vp.DeviceScaleFactor,
				},
			})
		}
	}
}

func (v *viewerRuntime) handleCanvasResize(vp protocol.Viewport) {
	v.stateMu.Lock()
	v.canvasW = vp.Width
	v.canvasH = vp.Height
	var rerender *media.Frame
	srcW, srcH := 0, 0
	if v.lastFrame != nil {
		srcW, srcH = v.lastFrame.Width, v.lastFrame.Height
		if v.focusedPage.Kind == protocol.WorkspaceAgent {
			rerender = v.lastFrame
		}
	}
	tr := v.currentTransformLocked(srcW, srcH)
	v.stateMu.Unlock()

	v.parser.SetCanvasTransform(tr)
	if rerender != nil {
		_ = v.renderDecodedFrame(rerender)
	}
}

func (v *viewerRuntime) pumpInput(ctx context.Context, cancel context.CancelFunc) {
	if len(v.prefetched) > 0 && v.handleInputBytes(ctx, v.prefetched, cancel) {
		return
	}
	if v.in == nil {
		return
	}
	chunks := startInputReader(ctx, v.in)
	for {
		select {
		case <-ctx.Done():
			return
		case chunk, ok := <-chunks:
			if !ok {
				return
			}
			if len(chunk.data) > 0 && v.handleInputBytes(ctx, chunk.data, cancel) {
				return
			}
			if chunk.err != nil {
				return
			}
		}
	}
}

func (v *viewerRuntime) handleInputBytes(ctx context.Context, data []byte, cancel context.CancelFunc) bool {
	events, err := v.parser.FeedEvents(data)
	for _, ev := range coalesceInputEvents(events) {
		if sendErr := v.handleInputEvent(ctx, ev); sendErr != nil {
			return true
		}
	}
	if errors.Is(err, term.ErrExitRequested) {
		v.exitRequested.Store(true)
		cancel()
		_ = v.sess.Close()
		return true
	}
	return false
}

func coalesceInputEvents(events []term.InputEvent) []term.InputEvent {
	if len(events) <= 1 {
		return events
	}
	out := make([]term.InputEvent, 0, len(events))
	for _, ev := range events {
		if len(out) > 0 && mergeMouseInputEvent(&out[len(out)-1], ev) {
			continue
		}
		out = append(out, ev)
	}
	return out
}

func mergeMouseInputEvent(prev *term.InputEvent, next term.InputEvent) bool {
	if prev.Kind != term.InputEventControl || next.Kind != term.InputEventControl {
		return false
	}
	if prev.Control == nil || next.Control == nil {
		return false
	}
	if prev.Control.Type != protocol.MessageTypeMouse || next.Control.Type != protocol.MessageTypeMouse {
		return false
	}
	pm, nm := prev.Control.Mouse, next.Control.Mouse
	if pm == nil || nm == nil || pm.Action != nm.Action || pm.Modifiers != nm.Modifiers {
		return false
	}
	switch pm.Action {
	case protocol.MouseMove:
		if pm.Button != nm.Button {
			return false
		}
		cloned := *nm
		prev.Control = &protocol.ControlMessage{Type: protocol.MessageTypeMouse, Mouse: &cloned}
		return true
	case protocol.MouseWheel:
		merged := *pm
		merged.X = nm.X
		merged.Y = nm.Y
		merged.DeltaX += nm.DeltaX
		merged.DeltaY += nm.DeltaY
		prev.Control = &protocol.ControlMessage{Type: protocol.MessageTypeMouse, Mouse: &merged}
		return true
	default:
		return false
	}
}

func (v *viewerRuntime) handleInputEvent(ctx context.Context, ev term.InputEvent) error {
	switch ev.Kind {
	case term.InputEventTopBarMouse:
		if ev.Mouse == nil {
			return nil
		}
		return v.handleTopBarMouse(ctx, *ev.Mouse)
	case term.InputEventShortcut:
		return v.handleShortcut(ctx, ev.Shortcut)
	case term.InputEventPaste:
		return v.handlePaste(ctx, ev.Paste)
	case term.InputEventControl:
		if ev.Control == nil {
			return nil
		}
		return v.handleControlInput(ctx, *ev.Control)
	default:
		return nil
	}
}

func (v *viewerRuntime) handleTopBarMouse(ctx context.Context, m term.MouseCellEvent) error {
	if m.Action != protocol.MouseDown || m.Button != protocol.MouseButtonLeft {
		return nil
	}
	act := v.topBar.HitTest(m.Col, m.Row)
	switch act.Kind {
	case term.TopBarActionFocusAddress:
		v.topBar.SetFocus(term.FocusAddressBar)
		_ = v.topBar.Render(v.cols())
		return nil
	case term.TopBarActionCancelAddress:
		v.exitAddressFocusIfNeeded()
		return nil
	case term.TopBarActionSelectTab:
		v.exitAddressFocusIfNeeded()
		return v.sendTab(ctx, protocol.TabEvent{Action: protocol.TabSelect, PageID: act.PageID})
	case term.TopBarActionCloseTab:
		v.exitAddressFocusIfNeeded()
		return v.sendTab(ctx, protocol.TabEvent{Action: protocol.TabClose, PageID: act.PageID})
	case term.TopBarActionNewTab:
		v.exitAddressFocusIfNeeded()
		return v.sendTab(ctx, protocol.TabEvent{Action: protocol.TabNew})
	case term.TopBarActionBack:
		v.exitAddressFocusIfNeeded()
		return v.sendNavigate(ctx, protocol.NavigateEvent{Action: protocol.NavigateBack})
	case term.TopBarActionForward:
		v.exitAddressFocusIfNeeded()
		return v.sendNavigate(ctx, protocol.NavigateEvent{Action: protocol.NavigateForward})
	case term.TopBarActionReload:
		v.exitAddressFocusIfNeeded()
		return v.sendNavigate(ctx, protocol.NavigateEvent{Action: protocol.NavigateReload})
	case term.TopBarActionTogglePause:
		v.exitAddressFocusIfNeeded()
		paused := v.topBar.IsSpacePaused(act.Space)
		return v.sendTakeover(ctx, protocol.TakeoverEvent{Space: act.Space, Paused: !paused})
	default:
		return nil
	}
}

func (v *viewerRuntime) handleShortcut(ctx context.Context, sc term.ShortcutKind) error {
	if sc == term.ShortcutFocusAddressBar {
		v.topBar.SetFocus(term.FocusAddressBar)
		_ = v.topBar.Render(v.cols())
		return nil
	}
	if v.topBar.Focus() != term.FocusCanvas {
		return nil
	}
	switch sc {
	case term.ShortcutNewTab:
		return v.sendTab(ctx, protocol.TabEvent{Action: protocol.TabNew})
	case term.ShortcutCloseTab:
		return v.sendTab(ctx, protocol.TabEvent{Action: protocol.TabClose, PageID: v.topBar.FocusedPageID()})
	case term.ShortcutNextTab:
		if nextID := v.topBar.AdjacentPageID(1); nextID != "" {
			return v.sendTab(ctx, protocol.TabEvent{Action: protocol.TabSelect, PageID: nextID})
		}
	case term.ShortcutPrevTab:
		if prevID := v.topBar.AdjacentPageID(-1); prevID != "" {
			return v.sendTab(ctx, protocol.TabEvent{Action: protocol.TabSelect, PageID: prevID})
		}
	case term.ShortcutTogglePause:
		focused, ok := v.topBar.FocusedPage()
		if !ok || focused.Kind != protocol.WorkspaceAgent {
			return nil
		}
		space := cmp.Or(focused.Space, "agent")
		return v.sendTakeover(ctx, protocol.TakeoverEvent{Space: space, Paused: !focused.AgentPaused})
	}
	return nil
}

func (v *viewerRuntime) handlePaste(ctx context.Context, text string) error {
	if text == "" {
		return nil
	}
	if v.topBar.Focus() == term.FocusAddressBar {
		v.topBar.InsertText(text)
		_ = v.topBar.Render(v.cols())
		return nil
	}
	for _, r := range text {
		s := string(r)
		evt := protocol.KeyEvent{Action: protocol.KeyDown, Key: s, Text: s}
		if err := v.sess.SendControl(ctx, protocol.ControlMessage{Type: protocol.MessageTypeKey, Key: &evt}); err != nil {
			return err
		}
	}
	return nil
}

func (v *viewerRuntime) handleControlInput(ctx context.Context, msg protocol.ControlMessage) error {
	if isPlainCtrlC(msg) {
		v.showToast(quitHintToastText, true)
	}
	if v.topBar.Focus() != term.FocusAddressBar {
		return v.sess.SendControl(ctx, msg)
	}
	if msg.Type == protocol.MessageTypeKey && msg.Key != nil {
		res := v.topBar.HandleAddressKey(*msg.Key)
		if res.Submitted {
			v.topBar.SetPendingURL(res.SubmitURL)
			v.topBar.SetFocus(term.FocusCanvas)
			_ = v.topBar.Render(v.cols())
			return v.sendNavigate(ctx, protocol.NavigateEvent{Action: protocol.NavigateURL, URL: res.SubmitURL})
		}
		if res.Canceled {
			v.topBar.SetFocus(term.FocusCanvas)
			_ = v.topBar.Render(v.cols())
			return nil
		}
		if res.Changed {
			_ = v.topBar.Render(v.cols())
		}
		return nil
	}
	if msg.Type == protocol.MessageTypeMouse && msg.Mouse != nil && msg.Mouse.Action == protocol.MouseDown {
		v.exitAddressFocusIfNeeded()
	}
	return v.sess.SendControl(ctx, msg)
}

func isPlainCtrlC(msg protocol.ControlMessage) bool {
	if msg.Type != protocol.MessageTypeKey || msg.Key == nil {
		return false
	}
	k := msg.Key
	if k.Action != protocol.KeyDown || k.Modifiers != protocol.ModCtrl {
		return false
	}
	return k.Key == "c" || k.Key == "C"
}

func (v *viewerRuntime) showToast(text string, alert bool) {
	v.toastMu.Lock()
	if v.toastStopped {
		v.toastMu.Unlock()
		return
	}
	v.toastSeq++
	seq := v.toastSeq
	if v.toastTimer != nil {
		v.toastTimer.Stop()
	}
	v.topBar.SetToast(text, alert)
	_ = v.topBar.Render(v.cols())
	v.toastTimer = time.AfterFunc(defaultToastDuration, func() {
		v.clearToastIfCurrent(seq)
	})
	v.toastMu.Unlock()
}

func (v *viewerRuntime) clearToastIfCurrent(seq uint64) {
	v.toastMu.Lock()
	defer v.toastMu.Unlock()
	if v.toastStopped || v.toastSeq != seq {
		return
	}
	v.topBar.ClearToast()
	_ = v.topBar.Render(v.cols())
}

func (v *viewerRuntime) stopToast() {
	v.toastMu.Lock()
	v.toastStopped = true
	if v.toastTimer != nil {
		v.toastTimer.Stop()
		v.toastTimer = nil
	}
	v.toastMu.Unlock()
}

func (v *viewerRuntime) exitAddressFocusIfNeeded() {
	if v.topBar.Focus() != term.FocusAddressBar {
		return
	}
	v.topBar.SetFocus(term.FocusCanvas)
	_ = v.topBar.Render(v.cols())
}

func (v *viewerRuntime) sendNavigate(ctx context.Context, evt protocol.NavigateEvent) error {
	return v.sess.SendControl(ctx, protocol.ControlMessage{
		Type:     protocol.MessageTypeNavigate,
		Navigate: &evt,
	})
}

func (v *viewerRuntime) sendTab(ctx context.Context, evt protocol.TabEvent) error {
	return v.sess.SendControl(ctx, protocol.ControlMessage{
		Type: protocol.MessageTypeTab,
		Tab:  &evt,
	})
}

func (v *viewerRuntime) sendTakeover(ctx context.Context, evt protocol.TakeoverEvent) error {
	return v.sess.SendControl(ctx, protocol.ControlMessage{
		Type:     protocol.MessageTypeTakeover,
		Takeover: &evt,
	})
}

type inputChunk struct {
	data []byte
	err  error
}

func startInputReader(ctx context.Context, r io.Reader) <-chan inputChunk {
	ch := make(chan inputChunk, 1)
	go func() {
		defer close(ch)
		buf := make([]byte, 4096)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				select {
				case ch <- inputChunk{data: bytes.Clone(buf[:n])}:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				select {
				case ch <- inputChunk{err: err}:
				case <-ctx.Done():
				}
				return
			}
		}
	}()
	return ch
}

func (v *viewerRuntime) renderVideoStream(ctx context.Context) error {
	for {
		pkt, err := v.sess.RecvVideo(ctx)
		if err != nil {
			return err
		}
		frame, err := v.dec.Decode(&media.EncodedPacket{
			Codec:     media.Codec(pkt.Codec),
			Data:      pkt.Data,
			Timestamp: pkt.Timestamp,
			KeyFrame:  pkt.KeyFrame,
		})
		if errors.Is(err, media.ErrAwaitingKeyFrame) {
			continue
		}
		if err != nil {
			return err
		}
		if err := v.renderDecodedFrame(frame); err != nil {
			return err
		}
	}
}

func (v *viewerRuntime) renderDecodedFrame(frame *media.Frame) error {
	v.renderMu.Lock()
	defer v.renderMu.Unlock()

	v.stateMu.Lock()
	v.lastFrame = frame
	tr := v.currentTransformLocked(frame.Width, frame.Height)
	v.stateMu.Unlock()

	v.parser.SetCanvasTransform(tr)

	width, height, data := frame.Width, frame.Height, frame.Data
	if tr.Active() {
		scaled := term.ScaleAspectFitRGBA(term.RGBAImage{
			Width:  frame.Width,
			Height: frame.Height,
			Data:   frame.Data,
		}, tr)
		width, height, data = scaled.Width, scaled.Height, scaled.Data
	}
	if err := v.renderer.RenderRGBA(width, height, data); err != nil {
		return err
	}
	_ = v.topBar.PlaceCursor()
	return nil
}

func isExpectedClose(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return true
	}
	return errors.Is(err, io.EOF) || errors.Is(err, transport.ErrSessionClosed) || errors.Is(err, context.Canceled)
}

func preferredCodecs(primary media.Codec) []string {
	switch primary {
	case media.CodecVP8:
		return []string{string(media.CodecVP8), string(media.CodecH264)}
	default:
		return []string{string(media.CodecH264), string(media.CodecVP8)}
	}
}

type pipeReadWriter struct {
	pipe *ssh.Pipe
}

func (p pipeReadWriter) Read(b []byte) (int, error) {
	return p.pipe.Stdout.Read(b)
}

func (p pipeReadWriter) Write(b []byte) (int, error) {
	return p.pipe.Stdin.Write(b)
}

type closeFunc func() error

func (f closeFunc) Close() error {
	if f == nil {
		return nil
	}
	return f()
}

func Run(ctx context.Context, cfg Config) error {
	client := NewClient(cfg)
	defer client.Close()
	return client.Run(ctx)
}
