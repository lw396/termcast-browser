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

	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/ssh"
	"github.com/lw396/termcast-browser/internal/term"
	"github.com/lw396/termcast-browser/internal/transport"
)

const (
	fallbackCellWidthPx  = 10
	fallbackCellHeightPx = 20
)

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
	if c.Session() == nil {
		if _, err := c.Connect(ctx); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
	}

	out := c.cfg.Stdout
	if out == nil {
		out = os.Stdout
	}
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
	defer renderer.Close()

	parser := term.NewInputParser()
	parser.SetWinSize(initialWS)

	rt := &viewerRuntime{
		sess:       c.Session(),
		dec:        dec,
		renderer:   renderer,
		parser:     parser,
		in:         probeRes.Input,
		prefetched: probeRes.Prefetched,
		winSrc:     winSrc,
	}
	return rt.run(ctx)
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
			Width:             ws.WidthPx,
			Height:            ws.HeightPx,
			DeviceScaleFactor: 1,
		}
	}
	if ws.Cols > 0 && ws.Rows > 0 {
		return protocol.Viewport{
			Width:             ws.Cols * fallbackCellWidthPx,
			Height:            ws.Rows * fallbackCellHeightPx,
			DeviceScaleFactor: 1,
		}
	}
	return protocol.Viewport{}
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
	parser        *term.InputParser
	in            io.Reader
	prefetched    []byte
	winSrc        WinSizeSource
	exitRequested atomic.Bool
}

func (v *viewerRuntime) run(ctx context.Context) error {
	loopCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	videoErrCh := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Go(func() {
		err := renderVideoStream(loopCtx, v.sess, v.dec, v.renderer)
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

	ctrlErr := v.drainControl(loopCtx)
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

func (v *viewerRuntime) drainControl(ctx context.Context) error {
	for {
		if _, err := v.sess.RecvControl(ctx); err != nil {
			return err
		}
	}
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
			v.parser.SetWinSize(ws)
			vp := viewportFromWinSize(ws)
			if vp.Width <= 0 || vp.Height <= 0 {
				continue
			}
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
	msgs, err := v.parser.Feed(data)
	for _, msg := range msgs {
		if sendErr := v.sess.SendControl(ctx, msg); sendErr != nil {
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

func renderVideoStream(ctx context.Context, sess transport.Session, dec media.Decoder, renderer *term.Renderer) error {
	for {
		pkt, err := sess.RecvVideo(ctx)
		if err != nil {
			return err
		}
		frame, err := dec.Decode(&media.EncodedPacket{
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
		if err := renderer.RenderRGBA(frame.Width, frame.Height, frame.Data); err != nil {
			return err
		}
	}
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
