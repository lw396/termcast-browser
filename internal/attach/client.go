package attach

import (
	"cmp"
	"context"
	"errors"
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

var ErrNotImplemented = errors.New("attach: not implemented")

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
	if c.Session() == nil {
		if _, err := c.Connect(ctx); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
	}

	codec := media.Codec(cmp.Or(c.negotiatedCodec(), string(c.cfg.Codec)))
	dec, err := media.NewFFmpegDecoder(media.DecoderConfig{
		Codec:     codec,
		FFmpegBin: c.cfg.FFmpegBin,
	})
	if err != nil {
		return err
	}
	defer dec.Close()

	renderer, _ := c.initRenderer(ctx)
	defer renderer.Close()

	return runViewerLoop(ctx, c.Session(), dec, renderer)
}

func (c *Client) initRenderer(ctx context.Context) (*term.Renderer, []byte) {
	in := c.cfg.Stdin
	if in == nil {
		in = os.Stdin
	}
	out := c.cfg.Stdout
	if out == nil {
		out = os.Stdout
	}

	renderer := term.NewRenderer(out)
	res, err := renderer.Probe(ctx, in)
	if err != nil {
		return renderer, nil
	}
	return renderer, res.Prefetched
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

func runViewerLoop(ctx context.Context, sess transport.Session, dec media.Decoder, renderer *term.Renderer) error {
	loopCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	videoErrCh := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Go(func() {
		err := renderVideoStream(loopCtx, sess, dec, renderer)
		videoErrCh <- err
		if err != nil {
			cancel()
		}
	})

	var ctrlErr error
	for {
		if _, err := sess.RecvControl(loopCtx); err != nil {
			ctrlErr = err
			break
		}
	}

	cancel()
	_ = sess.Close()
	wg.Wait()

	if videoErr := <-videoErrCh; videoErr != nil && !isExpectedClose(ctx, videoErr) {
		return videoErr
	}
	if isExpectedClose(ctx, ctrlErr) {
		return nil
	}
	return ctrlErr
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
