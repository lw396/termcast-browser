package serve

import (
	"cmp"
	"context"

	"github.com/lw396/termcast-browser/internal/chrome"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/rtc"
)

const (
	DefaultUDPPort = 45678
	DefaultCDPAddr = "127.0.0.1:9222"
)

type DaemonConfig struct {
	SocketPath  string
	ListenAddr  string
	UDPPort     int
	CDPAddr     string
	UserDataDir string
	ChromeBin   string
	NAT1To1IPs  []string
	Codec       media.Codec
}

type Daemon struct {
	cfg     DaemonConfig
	browser *chrome.Process
	rtc     *rtc.Server
	ipc     *IPCServer
}

func NewDaemon(cfg DaemonConfig) (*Daemon, error) {
	cfg.SocketPath = cmp.Or(cfg.SocketPath, DefaultSocketPath())
	cfg.UDPPort = cmp.Or(cfg.UDPPort, DefaultUDPPort)
	cfg.CDPAddr = cmp.Or(cfg.CDPAddr, DefaultCDPAddr)
	cfg.Codec = cmp.Or(cfg.Codec, media.CodecH264)

	rtcServer, err := rtc.NewServer(rtc.ServerConfig{
		ListenAddr: cfg.ListenAddr,
		UDPPort:    cfg.UDPPort,
		NAT1To1IPs: cfg.NAT1To1IPs,
	})
	if err != nil {
		return nil, err
	}

	return &Daemon{
		cfg: cfg,
		browser: chrome.NewProcess(chrome.ProcessConfig{
			Binary:      cfg.ChromeBin,
			CDPAddr:     cfg.CDPAddr,
			UserDataDir: cfg.UserDataDir,
		}),
		rtc: rtcServer,
		ipc: NewIPCServer(cfg.SocketPath),
	}, nil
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
