package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/lw396/termcast-browser/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()

	if err := cli.Run(ctx, os.Args); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "termcast-browser: %v\n", err)
		os.Exit(1)
	}
}
