package attach

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/lw396/termcast-browser/internal/config"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/ssh"
	"github.com/lw396/termcast-browser/internal/term"
	"github.com/lw396/termcast-browser/internal/transport"
)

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

type stderrProvider interface {
	Stderr() string
}

type liveStderrStopper interface {
	StopLiveStderr()
}

type Config struct {
	Host            string
	SSHBin          string
	RemoteBin       string
	SocketPath      string
	ConfigPath      string
	Preferences     config.ViewerConfig
	Codec           media.Codec
	DPR             float64
	GraphicsMode    term.GraphicsMode
	Quality         string
	Viewport        protocol.Viewport
	FFmpegBin       string
	NoAutoInstall   bool
	QUICDialTimeout time.Duration
	DisableQUIC     bool
	Reconnect       ReconnectPolicy
	Stdin           io.Reader
	Stdout          io.Writer
	LiveStderr      io.Writer
	WinSize         WinSizeSource
	BeforeConnect   func(ctx context.Context) error
	DialLocal       func(ctx context.Context) (io.ReadWriteCloser, error)
}

type Client struct {
	cfg Config

	mu                 sync.Mutex
	liveStderrDisabled bool
	switchable         *transport.SwitchableSession
	serverHello        protocol.ServerHello
}

func NewClient(cfg Config) *Client {
	return &Client{cfg: cfg}
}

func (c *Client) isLocal() bool {
	return c.cfg.Host == ""
}

type dialedSession struct {
	sw    *transport.SwitchableSession
	hello protocol.ServerHello
}

func (c *Client) Connect(ctx context.Context) (protocol.ServerHello, error) {
	c.mu.Lock()
	vp := c.cfg.Viewport
	c.mu.Unlock()

	dialed, err := c.dialSession(ctx, vp)
	if err != nil {
		return protocol.ServerHello{}, err
	}
	c.setActiveSession(dialed.sw, dialed.hello)
	return dialed.hello, nil
}

func (c *Client) dialSession(ctx context.Context, vp protocol.Viewport) (dialedSession, error) {
	if err := media.ValidateCodec(c.mutableSettings().codec); err != nil {
		return dialedSession{}, fmt.Errorf("attach: %w", err)
	}
	conn, err := c.dial(ctx)
	if err != nil {
		return dialedSession{}, err
	}

	hello, err := c.performHandshake(ctx, conn, vp)
	if err != nil {
		return dialedSession{}, err
	}
	if stopper, ok := conn.(liveStderrStopper); ok {
		stopper.StopLiveStderr()
	}
	return dialedSession{
		sw:    transport.NewSwitchableSession(transport.NewStreamSession(conn)),
		hello: hello,
	}, nil
}

func (c *Client) setActiveSession(sw *transport.SwitchableSession, hello protocol.ServerHello) {
	c.mu.Lock()
	prev := c.switchable
	c.switchable = sw
	c.serverHello = hello
	c.mu.Unlock()
	if prev != nil && prev != sw {
		_ = prev.Close()
	}
}

func (c *Client) dial(ctx context.Context) (io.ReadWriteCloser, error) {
	if !c.isLocal() {
		return ssh.Connect(ctx, c.sshConnectConfig())
	}
	if c.cfg.DialLocal != nil {
		return c.cfg.DialLocal(ctx)
	}
	if c.cfg.SocketPath != "" {
		var d net.Dialer
		return d.DialContext(ctx, "unix", c.cfg.SocketPath)
	}
	return nil, errors.New("attach: local mode requires DialLocal or SocketPath")
}

func (c *Client) sshConnectConfig() ssh.ConnectConfig {
	c.mu.Lock()
	liveStderr := c.cfg.LiveStderr
	if c.liveStderrDisabled {
		liveStderr = nil
	}
	c.mu.Unlock()

	return ssh.ConnectConfig{
		Host:          c.cfg.Host,
		SSHBin:        c.cfg.SSHBin,
		RemoteBin:     c.cfg.RemoteBin,
		SocketPath:    c.cfg.SocketPath,
		NoAutoInstall: c.cfg.NoAutoInstall,
		LiveStderr:    liveStderr,
	}
}

func (c *Client) Session() transport.Session {
	c.mu.Lock()
	sw := c.switchable
	c.mu.Unlock()
	if sw == nil {
		return nil
	}
	return sw
}

func (c *Client) Run(ctx context.Context) error {
	winSrc, initialWS := c.prepareInitialViewport()
	if c.cfg.BeforeConnect != nil {
		if err := c.cfg.BeforeConnect(ctx); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
	}
	if err := c.ensureConnected(ctx); err != nil {
		return err
	}
	if c.Session() == nil {
		return nil
	}

	terminal, err := term.Open(c.cfg.Stdin, cmp.Or[io.Writer](c.cfg.Stdout, os.Stdout))
	if err != nil {
		return err
	}
	defer func() { _ = terminal.Close() }()
	c.disableLiveStderr()

	dec, err := c.newDecoder()
	if err != nil {
		return err
	}

	out := terminal.Out()
	renderer, probeRes := c.initRenderer(ctx, out)
	renderer.SetOrigin(term.TopBarRows+1, 1)
	if cols, rows := initialWS.CanvasCells(term.TopBarRows); cols > 0 && rows > 0 {
		renderer.SetCanvasCells(cols, rows)
	}
	defer func() { _ = renderer.Close() }()

	uiCtx, cancelUI := context.WithCancel(ctx)
	defer cancelUI()

	rt := c.buildViewerRuntime(uiCtx, runtimeSetup{
		dec:       dec,
		renderer:  renderer,
		probeRes:  probeRes,
		out:       out,
		winSrc:    winSrc,
		initialWS: initialWS,
	})
	return rt.run(ctx)
}

type runtimeSetup struct {
	dec       media.Decoder
	renderer  *term.Renderer
	probeRes  term.ProbeResult
	out       io.Writer
	winSrc    WinSizeSource
	initialWS term.WinSize
}

func (c *Client) buildViewerRuntime(uiCtx context.Context, setup runtimeSetup) *viewerRuntime {
	parser := term.NewInputParser()
	parser.SetWinSize(setup.initialWS)
	parser.SetTopBarRows(term.TopBarRows)

	theme := term.NewTheme(setup.probeRes.Colors)
	topBar := term.NewTopBar(setup.out)
	topBar.SetWidth(setup.initialWS.Cols)
	topBar.SetTheme(theme)
	setup.renderer.SetCursorRestore(topBar.CursorSequence)

	settingsModal := term.NewSettingsModal(setup.out)
	settingsModal.SetTheme(theme)
	settingsModal.SetWinSize(setup.initialWS)

	var inputChunks <-chan inputChunk
	if setup.probeRes.Input != nil {
		inputChunks = startInputReader(uiCtx, setup.probeRes.Input)
	}
	var resizeCh <-chan term.WinSize
	if setup.winSrc != nil {
		resizeCh, _ = setup.winSrc.Watch(uiCtx)
	}

	c.mu.Lock()
	vp := c.cfg.Viewport
	codec := c.serverHello.Codec
	c.mu.Unlock()

	baseTransport := transportModeSSH
	targetHost := c.cfg.Host
	if c.isLocal() {
		baseTransport = transportModeLocal
		targetHost = localTargetLabel
	}

	physW, physH := setup.initialWS.CanvasPhysicalSize(term.TopBarRows)
	if physW <= 0 || physH <= 0 {
		physW, physH = vp.Width, vp.Height
	}
	rt := &viewerRuntime{
		sess:               c.Session(),
		dec:                setup.dec,
		renderer:           setup.renderer,
		topBar:             topBar,
		settingsModal:      settingsModal,
		theme:              theme,
		toast:              newToastController(topBar),
		parser:             parser,
		inputChunks:        inputChunks,
		resizeCh:           resizeCh,
		out:                setup.out,
		baseTransport:      baseTransport,
		targetHost:         targetHost,
		configPath:         c.cfg.ConfigPath,
		probedGraphicsMode: cmp.Or(setup.probeRes.Mode, term.GraphicsModeInline),
		onDPRChanged:       c.updateDPR,
		onQualityChanged:   c.updateQuality,
		onCodecChanged:     c.updateCodec,
		onQUICChanged:      c.updateDisableQUIC,
		transportMode:      baseTransport,
		negotiatedCodec:    codec,
		winSize:            setup.initialWS,
		dprOverride:        c.cfg.DPR,
		prefs:              c.initialPreferences(),
		canvasW:            physW,
		canvasH:            physH,
		viewport:           vp,
		reconnect:          c.reconnectSession,
		acceptSession:      c.setActiveSession,
		reconnectPolicy:    c.cfg.Reconnect,
	}
	rt.quicUpgrade = c.quicUpgradeFunc(rt.onQUICUpgraded)
	rt.syncInputTransform()
	return rt
}

func (c *Client) disableLiveStderr() {
	c.mu.Lock()
	c.liveStderrDisabled = true
	c.mu.Unlock()
}

func (c *Client) reconnectSession(ctx context.Context, req reconnectRequest) (reconnectedSession, error) {
	dialed, err := c.dialSession(ctx, req.viewport)
	if err != nil {
		return reconnectedSession{}, err
	}
	dec, err := c.newDecoderForCodec(dialed.hello.Codec)
	if err != nil {
		_ = dialed.sw.Close()
		return reconnectedSession{}, err
	}
	return reconnectedSession{
		sw:          dialed.sw,
		hello:       dialed.hello,
		dec:         dec,
		quicUpgrade: c.quicUpgradeFuncFor(dialed.sw, dialed.hello.QUIC, req.onUpgraded),
	}, nil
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
		res = term.ProbeResult{Mode: renderer.Mode(), Input: c.cfg.Stdin}
	}
	if c.cfg.GraphicsMode != "" {
		renderer.SetMode(c.cfg.GraphicsMode)
	}
	return renderer, res
}

func (c *Client) Close() error {
	c.mu.Lock()
	sw := c.switchable
	c.switchable = nil
	c.mu.Unlock()

	if sw != nil {
		return sw.Close()
	}
	return nil
}

func (c *Client) quicUpgradeFunc(onUpgraded func()) func(context.Context) {
	c.mu.Lock()
	sw := c.switchable
	offer := c.serverHello.QUIC
	c.mu.Unlock()
	return c.quicUpgradeFuncFor(sw, offer, onUpgraded)
}

func (c *Client) quicUpgradeFuncFor(sw *transport.SwitchableSession, offer *protocol.QUICBootstrap, onUpgraded func()) func(context.Context) {
	if c.isLocal() || c.mutableSettings().disableQUIC || sw == nil || offer == nil {
		return nil
	}
	params := quicUpgradeParams{
		sw:         sw,
		offer:      offer,
		host:       c.cfg.Host,
		timeout:    c.cfg.QUICDialTimeout,
		onUpgraded: onUpgraded,
	}
	return func(ctx context.Context) {
		runQUICHotUpgrade(ctx, params)
	}
}

func (c *Client) newDecoder() (media.Decoder, error) {
	return c.newDecoderForCodec(c.negotiatedCodec())
}

func (c *Client) newDecoderForCodec(negotiated string) (media.Decoder, error) {
	codec := media.Codec(cmp.Or(negotiated, string(c.mutableSettings().codec)))
	return media.NewDecoder(media.DecoderConfig{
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
	c.mu.Lock()
	if c.cfg.Viewport.Width <= 0 || c.cfg.Viewport.Height <= 0 {
		c.cfg.Viewport = ws.CanvasViewportWithDPR(term.TopBarRows, c.cfg.DPR)
	}
	c.mu.Unlock()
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

func (c *Client) negotiatedCodec() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.serverHello.Codec
}

func (c *Client) preferredCodecs() []string {
	primary := cmp.Or(c.mutableSettings().codec, media.DefaultCodecForMode(c.isLocal()))
	return media.PreferredCodecs(primary)
}

func (c *Client) performHandshake(ctx context.Context, conn io.ReadWriteCloser, vp protocol.Viewport) (protocol.ServerHello, error) {
	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.Close()
	})
	defer stopCancel()

	live := c.mutableSettings()
	req := protocol.ClientHello{
		Version:  protocol.Version,
		Viewport: vp,
		Codecs:   media.PreferredCodecs(cmp.Or(live.codec, media.DefaultCodecForMode(c.isLocal()))),
		QUIC:     !c.isLocal() && !live.disableQUIC,
		Quality:  live.quality,
	}
	hello, err := transport.ClientHandshake(ctx, conn, req)
	if err != nil {
		_ = conn.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return protocol.ServerHello{}, ctxErr
		}
		target := cmp.Or(c.cfg.Host, "local host daemon")
		if sp, ok := conn.(stderrProvider); ok {
			if stderr := strings.TrimSpace(sp.Stderr()); stderr != "" {
				return protocol.ServerHello{}, fmt.Errorf("handshake with %s failed: %w (ssh stderr: %s)", target, err, stderr)
			}
		}
		return protocol.ServerHello{}, fmt.Errorf("handshake with %s failed: %w", target, err)
	}
	return hello, nil
}

func Run(ctx context.Context, cfg Config) error {
	client := NewClient(cfg)
	defer func() { _ = client.Close() }()
	return client.Run(ctx)
}
