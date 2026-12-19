package cli

import (
	"fmt"
	"os"

	"github.com/lw396/termcast-browser/internal/attach"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/urfave/cli/v2"
)

func attachCommand() *cli.Command {
	return &cli.Command{
		Name:      "attach",
		Usage:     "Open the remote Personal Browser in this terminal over SSH",
		ArgsUsage: "<ssh-host>",
		Flags:     attachFlags(),
		Action:    runAttach,
	}
}

func attachFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:  "ssh-bin",
			Usage: "SSH executable used to connect to the remote host",
			Value: "ssh",
		},
		&cli.StringFlag{
			Name:  "remote-bin",
			Usage: "Path to termcast-browser binary on the remote host",
			Value: "termcast-browser",
		},
		&cli.StringFlag{
			Name:  "socket",
			Usage: "Override remote Unix Domain Socket path passed to connect",
		},
		&cli.StringFlag{
			Name:  "codec",
			Usage: "Preferred video codec (h264 or vp8)",
			Value: string(media.CodecH264),
		},
		&cli.StringFlag{
			Name:  "ffmpeg-bin",
			Usage: "Path to ffmpeg executable (auto-detected from PATH or Playwright cache if empty)",
		},
	}
}

func runAttach(c *cli.Context) error {
	host := c.Args().First()
	if host == "" {
		return fmt.Errorf("missing required <ssh-host> argument")
	}

	return attach.Run(c.Context, attach.Config{
		Host:       host,
		SSHBin:     c.String("ssh-bin"),
		RemoteBin:  c.String("remote-bin"),
		SocketPath: c.String("socket"),
		Codec:      media.Codec(c.String("codec")),
		FFmpegBin:  c.String("ffmpeg-bin"),
		Stdin:      os.Stdin,
		Stdout:     os.Stdout,
	})
}
