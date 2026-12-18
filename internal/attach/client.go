package attach

import (
	"cmp"
	"context"
	"errors"

	"github.com/lw396/termcast-browser/internal/media"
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
}

type Client struct {
	cfg     Config
	sshCfg  ssh.ConnectConfig
	session transport.Session
	decoder media.Decoder
	term    *term.Terminal
	topBar  *term.TopBar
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

func (c *Client) Run(_ context.Context) error {
	return ErrNotImplemented
}

func (c *Client) Close() error {
	return nil
}

func Run(ctx context.Context, cfg Config) error {
	client := NewClient(cfg)
	defer client.Close()
	return client.Run(ctx)
}
