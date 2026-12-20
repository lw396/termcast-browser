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
	Codec           media.Codec
	DPR             float64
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
	cfg    Config
	sshCfg ssh.ConnectConfig

	mu          sync.Mutex
	conn        io.ReadWriteCloser
	switchable  *transport.SwitchableSession
	session     transport.Session
	serverHello protocol.ServerHello
}

func NewClient(cfg Config) *Client {
	return &Client{
		cfg: cfg,
		sshCfg: ssh.ConnectConfig{
			Host:          cfg.Host,
			SSHBin:        cfg.SSHBin,
			RemoteBin:     cfg.RemoteBin,
			SocketPath:    cfg.SocketPath,
			NoAutoInstall: cfg.NoAutoInstall,
			LiveStderr:    cfg.LiveStderr,
		},
	}
}

func (c *Client) isLocal() bool {
	return c.cfg.Host == ""
}

func (c *Client) Connect(ctx context.Context) (protocol.ServerHello, error) {
	if c.cfg.Codec != "" && !media.IsSupportedCodec(c.cfg.Codec) {
		return protocol.ServerHello{}, fmt.Errorf("attach: unsupported codec %q", c.cfg.Codec)
	}
	conn, err := c.dial(ctx)
	if err != nil {
		return protocol.ServerHello{}, err
	}

	hello, err := c.performHandshake(ctx, conn)
	if err != nil {
		return protocol.ServerHello{}, err
	}
	if stopper, ok := conn.(liveStderrStopper); ok {
		stopper.StopLiveStderr()
	}

	sw := transport.NewSwitchableSession(transport.NewStreamSession(conn))

	c.mu.Lock()
	c.conn = conn
	c.switchable = sw
	c.session = sw
	c.serverHello = hello
	c.mu.Unlock()
	return hello, nil
}

func (c *Client) dial(ctx context.Context) (io.ReadWriteCloser, error) {
	if !c.isLocal() {
		c.mu.Lock()
		sshCfg := c.sshCfg
		c.mu.Unlock()
		return ssh.Connect(ctx, sshCfg)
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

func (c *Client) Session() transport.Session {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.session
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

	topBar := term.NewTopBar(setup.out)
	topBar.SetWidth(setup.initialWS.Cols)
	topBar.SetTheme(term.NewTheme(setup.probeRes.Colors))
	setup.renderer.SetCursorRestore(topBar.CursorSequence)

	var inputChunks <-chan inputChunk
	if setup.probeRes.Input != nil {
		inputChunks = startInputReader(uiCtx, setup.probeRes.Input)
	}
	var resizeCh <-chan term.WinSize
	if setup.winSrc != nil {
		resizeCh, _ = setup.winSrc.Watch(uiCtx)
	}

	physW, physH := setup.initialWS.CanvasPhysicalSize(term.TopBarRows)
	if physW <= 0 || physH <= 0 {
		physW, physH = c.cfg.Viewport.Width, c.cfg.Viewport.Height
	}
	rt := &viewerRuntime{
		sess:            c.Session(),
		dec:             setup.dec,
		renderer:        setup.renderer,
		topBar:          topBar,
		parser:          parser,
		inputChunks:     inputChunks,
		resizeCh:        resizeCh,
		out:             setup.out,
		dprOverride:     c.cfg.DPR,
		canvasW:         physW,
		canvasH:         physH,
		viewport:        c.cfg.Viewport,
		quicUpgrade:     c.quicUpgradeFunc(),
		reconnect:       c.reconnectSession,
		reconnectPolicy: c.cfg.Reconnect,
	}
	rt.syncInputTransform()
	return rt
}

func (c *Client) disableLiveStderr() {
	c.mu.Lock()
	c.sshCfg.LiveStderr = nil
	c.mu.Unlock()
}

func (c *Client) reconnectSession(ctx context.Context, vp protocol.Viewport) (reconnectedSession, error) {
	_ = c.Close()
	c.mu.Lock()
	if vp.Width > 0 && vp.Height > 0 {
		c.cfg.Viewport = vp
	}
	c.mu.Unlock()

	if _, err := c.Connect(ctx); err != nil {
		return reconnectedSession{}, err
	}
	dec, err := c.newDecoder()
	if err != nil {
		_ = c.Close()
		return reconnectedSession{}, err
	}
	return reconnectedSession{
		sess:        c.Session(),
		dec:         dec,
		quicUpgrade: c.quicUpgradeFunc(),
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
		return renderer, term.ProbeResult{Input: c.cfg.Stdin}
	}
	return renderer, res
}

func (c *Client) Close() error {
	c.mu.Lock()
	sess := c.session
	conn := c.conn
	c.switchable = nil
	c.session = nil
	c.conn = nil
	c.mu.Unlock()

	if sess != nil {
		return sess.Close()
	}
	if conn != nil {
		return conn.Close()
	}
	return nil
}

func (c *Client) quicUpgradeFunc() func(context.Context) {
	if c.isLocal() || c.cfg.DisableQUIC {
		return nil
	}
	c.mu.Lock()
	sw := c.switchable
	offer := c.serverHello.QUIC
	c.mu.Unlock()
	if sw == nil || offer == nil {
		return nil
	}
	params := quicUpgradeParams{
		sw:      sw,
		offer:   offer,
		host:    c.cfg.Host,
		timeout: c.cfg.QUICDialTimeout,
	}
	return func(ctx context.Context) {
		runQUICHotUpgrade(ctx, params)
	}
}

func (c *Client) newDecoder() (media.Decoder, error) {
	codec := media.Codec(cmp.Or(c.negotiatedCodec(), string(c.cfg.Codec)))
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
	if c.cfg.Viewport.Width <= 0 || c.cfg.Viewport.Height <= 0 {
		c.cfg.Viewport = ws.CanvasViewportWithDPR(term.TopBarRows, c.cfg.DPR)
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

func (c *Client) negotiatedCodec() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.serverHello.Codec
}

func (c *Client) preferredCodecs() []string {
	if c.cfg.Codec != "" {
		return media.PreferredCodecs(c.cfg.Codec)
	}
	if c.isLocal() {
		return media.PreferredCodecs(media.CodecRaw)
	}
	return media.PreferredCodecs(media.DefaultCodec)
}

func (c *Client) performHandshake(ctx context.Context, conn io.ReadWriteCloser) (protocol.ServerHello, error) {
	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.Close()
	})
	defer stopCancel()

	c.mu.Lock()
	vp := c.cfg.Viewport
	c.mu.Unlock()

	req := protocol.ClientHello{
		Version:  protocol.Version,
		Viewport: vp,
		Codecs:   c.preferredCodecs(),
		QUIC:     !c.isLocal() && !c.cfg.DisableQUIC,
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
