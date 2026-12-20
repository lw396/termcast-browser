package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"

	"github.com/lw396/termcast-browser/internal/attach"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/serve"
	"github.com/lw396/termcast-browser/internal/ssh"
	"github.com/lw396/termcast-browser/internal/term"
	"github.com/urfave/cli/v2"
)

func attachCommand() *cli.Command {
	return &cli.Command{
		Name:      "attach",
		Usage:     "Open the Personal Browser in this terminal (local by default, or over SSH when <ssh-host> is given)",
		ArgsUsage: "[ssh-host]",
		Flags:     attachFlags(),
		Action:    runAttach,
	}
}

func localAttachFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:  "socket",
			Usage: "Override Unix Domain Socket path of the Host Daemon",
		},
		&cli.StringFlag{
			Name:  "codec",
			Usage: "Preferred video codec (default: raw locally, h264 over SSH; options: raw, h264, vp8)",
		},
		&cli.StringFlag{
			Name:  "dpr",
			Usage: "Device pixel ratio for HiDPI rendering (auto or a positive number like 2)",
			Value: "auto",
		},
	}
}

func attachFlags() []cli.Flag {
	flags := []cli.Flag{
		&cli.StringFlag{
			Name:  "ssh-bin",
			Usage: "SSH executable used to connect to the remote host",
			Value: ssh.DefaultSSHBin,
		},
		&cli.StringFlag{
			Name:  "remote-bin",
			Usage: "Path to termcast-browser binary on the remote host",
			Value: ssh.DefaultRemoteBin,
		},
	}
	return append(flags, localAttachFlags()...)
}

func runDefaultAttach(c *cli.Context) error {
	if c.Args().Present() {
		arg := c.Args().First()
		return fmt.Errorf("unknown command %q (use `termcast-browser attach %s` for remote SSH)", arg, arg)
	}
	return runLocalAttach(c)
}

func runAttach(c *cli.Context) error {
	if c.NArg() > 1 {
		return fmt.Errorf("too many arguments: expected at most one <ssh-host>")
	}
	host := c.Args().First()
	if host == "" {
		return runLocalAttach(c)
	}
	dpr, err := term.ParseDPR(c.String("dpr"))
	if err != nil {
		return err
	}

	return attach.Run(c.Context, attach.Config{
		Host:       host,
		SSHBin:     c.String("ssh-bin"),
		RemoteBin:  c.String("remote-bin"),
		SocketPath: c.String("socket"),
		Codec:      media.Codec(c.String("codec")),
		DPR:        dpr,
		Stdin:      os.Stdin,
		Stdout:     os.Stdout,
	})
}

func runLocalAttach(c *cli.Context) error {
	dpr, err := term.ParseDPR(c.String("dpr"))
	if err != nil {
		return err
	}
	socketPath := cmp.Or(c.String("socket"), serve.DefaultSocketPath())
	return attach.Run(c.Context, attach.Config{
		SocketPath: socketPath,
		Codec:      media.Codec(c.String("codec")),
		DPR:        dpr,
		Stdin:      os.Stdin,
		Stdout:     os.Stdout,
		DialLocal: func(ctx context.Context) (io.ReadWriteCloser, error) {
			return serve.DialOrStartDaemon(ctx, serve.ConnectConfig{
				SocketPath: socketPath,
				AutoStart:  true,
			})
		},
	})
}
