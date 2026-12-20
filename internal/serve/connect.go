package serve

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"time"
)

const (
	defaultStartTimeout = 15 * time.Second
	daemonPollInterval  = 15 * time.Millisecond
)

type ConnectConfig struct {
	SocketPath      string
	AutoStart       bool
	DaemonBin       string
	DaemonArgs      []string
	StartTimeout    time.Duration
	Stdin           io.Reader
	Stdout          io.Writer
	BeforeAutostart func(ctx context.Context) error
}

func RunConnect(ctx context.Context, cfg ConnectConfig) error {
	conn, err := DialOrStartDaemon(ctx, cfg)
	if err != nil {
		return err
	}
	defer conn.Close()

	return bridgeStdio(ctx, conn, cfg)
}

func DialOrStartDaemon(ctx context.Context, cfg ConnectConfig) (net.Conn, error) {
	cfg.SocketPath = cmp.Or(cfg.SocketPath, DefaultSocketPath())
	cfg.StartTimeout = cmp.Or(cfg.StartTimeout, defaultStartTimeout)

	conn, err := DialSocket(ctx, cfg.SocketPath)
	if err == nil {
		return conn, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if !cfg.AutoStart {
		return nil, fmt.Errorf("host daemon is not running at %s (autostart disabled): %w", cfg.SocketPath, err)
	}
	if cfg.BeforeAutostart != nil {
		if err := cfg.BeforeAutostart(ctx); err != nil {
			return nil, err
		}
	}

	proc, err := startDaemonDetached(cfg)
	if err != nil {
		return nil, err
	}
	return waitForDaemonSocket(ctx, cfg, proc)
}

func waitForDaemonSocket(ctx context.Context, cfg ConnectConfig, proc *os.Process) (net.Conn, error) {
	defer func() { _ = proc.Release() }()

	waitCtx, cancel := context.WithTimeout(ctx, cfg.StartTimeout)
	defer cancel()

	var lastErr error
	for {
		conn, err := DialSocket(waitCtx, cfg.SocketPath)
		if err == nil {
			return conn, nil
		}
		lastErr = err

		if exited, exitErr := pollDaemonExit(proc); exited {
			// A concurrent connect invocation may have won the socket race.
			if conn, dialErr := DialSocket(waitCtx, cfg.SocketPath); dialErr == nil {
				return conn, nil
			}
			return nil, fmt.Errorf("autostarted host daemon exited before socket became ready: %w", exitErr)
		}

		timer := time.NewTimer(daemonPollInterval)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			return nil, fmt.Errorf("timed out waiting for host daemon socket %s: %w", cfg.SocketPath, cmp.Or(lastErr, waitCtx.Err()))
		case <-timer.C:
		}
	}
}

func bridgeStdio(ctx context.Context, conn net.Conn, cfg ConnectConfig) error {
	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.Close()
	})
	defer stopCancel()

	downErr := make(chan error, 1)
	go func() {
		_, err := io.Copy(cfg.Stdout, conn)
		downErr <- err
	}()

	upErr := make(chan error, 1)
	go func() {
		_, err := io.Copy(conn, cfg.Stdin)
		upErr <- err
	}()

	select {
	case err := <-downErr:
		_ = conn.Close()
		return normalizeBridgeErr(ctx, err)
	case err := <-upErr:
		_ = conn.Close()
		<-downErr
		return normalizeBridgeErr(ctx, err)
	case <-ctx.Done():
		_ = conn.Close()
		<-downErr
		return nil
	}
}

func normalizeBridgeErr(ctx context.Context, err error) error {
	if err == nil || ctx.Err() != nil {
		return nil
	}
	if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}
