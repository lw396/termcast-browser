package attach

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/ssh"
	"github.com/lw396/termcast-browser/internal/term"
	"github.com/lw396/termcast-browser/internal/transport"
)

var ErrNotImplemented = errors.New("attach: not implemented")

type ConnectedSession struct {
	ServerHello protocol.ServerHello
	Session     transport.Session
}

type SessionHandler func(ctx context.Context, sess *ConnectedSession) error

type Config struct {
	Host       string
	SSHBin     string
	RemoteBin  string
	SocketPath string
	Codec      media.Codec
	Viewport   protocol.Viewport
	OnSession  SessionHandler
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
		_ = pipe.Close()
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
			return err
		}
	}

	c.mu.Lock()
	sess := c.session
	hello := c.serverHello
	c.mu.Unlock()

	if c.cfg.OnSession != nil {
		return c.cfg.OnSession(ctx, &ConnectedSession{
			ServerHello: hello,
			Session:     sess,
		})
	}
	return drainSession(ctx, sess)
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
		if stderr := strings.TrimSpace(pipe.Stderr()); stderr != "" {
			return protocol.ServerHello{}, fmt.Errorf("handshake with %s failed: %w (ssh stderr: %s)", c.cfg.Host, err, stderr)
		}
		return protocol.ServerHello{}, fmt.Errorf("handshake with %s failed: %w", c.cfg.Host, err)
	}
	return hello, nil
}

func drainSession(ctx context.Context, sess transport.Session) error {
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			if _, err := sess.RecvVideo(ctx); err != nil {
				return
			}
		}
	})

	var ctrlErr error
	for {
		if _, err := sess.RecvControl(ctx); err != nil {
			ctrlErr = err
			break
		}
	}

	_ = sess.Close()
	wg.Wait()
	if ctx.Err() != nil || errors.Is(ctrlErr, io.EOF) || errors.Is(ctrlErr, transport.ErrSessionClosed) {
		return nil
	}
	return ctrlErr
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
