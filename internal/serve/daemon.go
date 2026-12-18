package serve

import (
	"cmp"
	"context"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/transport"
)

const (
	DefaultCDPProxyAddr = "127.0.0.1:9222"
	DefaultQUICPort     = 0
)

type DaemonConfig struct {
	SocketPath     string
	CDPProxyAddr   string
	ExternalCDPURL string
	UserDataDir    string
	ChromeBin      string
	QUICListenAddr string
	QUICPort       int
	Codec          media.Codec
}

type Daemon struct {
	cfg     DaemonConfig
	browser *chrome.Process
	proxy   *chrome.Proxy
	ipc     *IPCServer
	quic    *transport.QUICServer
}

func NewDaemon(cfg DaemonConfig) (*Daemon, error) {
	cfg.SocketPath = cmp.Or(cfg.SocketPath, DefaultSocketPath())
	cfg.CDPProxyAddr = cmp.Or(cfg.CDPProxyAddr, DefaultCDPProxyAddr)
	cfg.UserDataDir = cmp.Or(cfg.UserDataDir, DefaultProfileDir())
	cfg.Codec = cmp.Or(cfg.Codec, media.CodecH264)

	d := &Daemon{
		cfg: cfg,
		proxy: chrome.NewProxy(chrome.ProxyConfig{
			ListenAddr:   cfg.CDPProxyAddr,
			UpstreamAddr: cfg.ExternalCDPURL,
			DefaultSpace: "agent",
		}),
		ipc: NewIPCServer(cfg.SocketPath),
	}

	if cfg.ExternalCDPURL == "" {
		d.browser = chrome.NewProcess(chrome.ProcessConfig{
			Binary:      cfg.ChromeBin,
			UserDataDir: cfg.UserDataDir,
		})
	}

	if cfg.QUICPort > 0 {
		q, err := transport.NewQUICServer(transport.QUICServerConfig{
			ListenAddr: cfg.QUICListenAddr,
			UDPPort:    cfg.QUICPort,
		})
		if err != nil {
			return nil, err
		}
		d.quic = q
	}

	return d, nil
}

func (d *Daemon) Run(_ context.Context) error {
	return ErrNotImplemented
}

func (d *Daemon) Close() error {
	return nil
}

func RunDaemon(ctx context.Context, cfg DaemonConfig) error {
	daemon, err := NewDaemon(cfg)
	if err != nil {
		return err
	}
	defer daemon.Close()
	return daemon.Run(ctx)
}
