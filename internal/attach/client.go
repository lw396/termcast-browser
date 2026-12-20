package attach

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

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
	cfg    Config
	sshCfg ssh.ConnectConfig

	mu          sync.Mutex
	pipe        *ssh.Pipe
	session     transport.Session
	serverHello protocol.ServerHello
}

func NewClient(cfg Config) *Client {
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
	if c.cfg.Codec != "" && !media.IsSupportedCodec(c.cfg.Codec) {
		return protocol.ServerHello{}, fmt.Errorf("attach: unsupported codec %q", c.cfg.Codec)
	}
	pipe, err := ssh.Connect(ctx, c.sshCfg)
	if err != nil {
		return protocol.ServerHello{}, err
	}

	hello, err := c.performHandshake(ctx, pipe)
	if err != nil {
		return protocol.ServerHello{}, err
	}

	sess := transport.NewStreamSession(pipe)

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

	terminal, err := term.Open(c.cfg.Stdin, cmp.Or[io.Writer](c.cfg.Stdout, os.Stdout))
	if err != nil {
		return err
	}
	defer terminal.Close()

	dec, err := c.newDecoder()
	if err != nil {
		return err
	}
	defer dec.Close()

	out := terminal.Out()
	renderer, probeRes := c.initRenderer(ctx, out)
	renderer.SetOrigin(term.TopBarRows+1, 1)
	defer renderer.Close()

	parser := term.NewInputParser()
	parser.SetWinSize(initialWS)
	parser.SetTopBarRows(term.TopBarRows)

	topBar := term.NewTopBar(out)
	topBar.SetWidth(initialWS.Cols)
	topBar.SetTheme(term.NewTheme(probeRes.Colors))
	renderer.SetCursorRestore(topBar.CursorSequence)

	rt := &viewerRuntime{
		sess:     c.Session(),
		dec:      dec,
		renderer: renderer,
		topBar:   topBar,
		parser:   parser,
		in:       probeRes.Input,
		winSrc:   winSrc,
		canvasW:  c.cfg.Viewport.Width,
		canvasH:  c.cfg.Viewport.Height,
	}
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
		c.cfg.Viewport = ws.CanvasViewport(term.TopBarRows)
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

func (c *Client) performHandshake(ctx context.Context, pipe *ssh.Pipe) (protocol.ServerHello, error) {
	stopCancel := context.AfterFunc(ctx, func() {
		_ = pipe.Close()
	})
	defer stopCancel()

	req := protocol.ClientHello{
		Version:  protocol.Version,
		Viewport: c.cfg.Viewport,
		Codecs:   media.PreferredCodecs(c.cfg.Codec),
	}
	hello, err := transport.ClientHandshake(ctx, pipe, req)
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

func Run(ctx context.Context, cfg Config) error {
	client := NewClient(cfg)
	defer client.Close()
	return client.Run(ctx)
}
