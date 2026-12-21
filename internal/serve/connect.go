package serve

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"github.com/lw396/termcast-browser/internal/paths"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/transport"
)

const (
	defaultStartTimeout         = 15 * time.Second
	daemonPollInterval          = 15 * time.Millisecond
	bridgeHalfCloseDrainTimeout = 2 * time.Second
)

type ConnectConfig struct {
	SocketPath      string
	AutoStart       bool
	NoAutoInstall   bool
	DaemonBin       string
	DaemonArgs      []string
	StartTimeout    time.Duration
	SSHConnection   string
	Stdin           io.Reader
	Stdout          io.Writer
	OnDownEOF       func()
	BeforeAutostart func(ctx context.Context) error
}

type writeCloser interface {
	CloseWrite() error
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
	cfg.SocketPath = cmp.Or(cfg.SocketPath, paths.SocketPath())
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

	sshConn := strings.TrimSpace(cmp.Or(cfg.SSHConnection, os.Getenv("SSH_CONNECTION")))
	upErr := make(chan error, 1)
	go func() {
		err := copyUpstream(conn, cfg.Stdin, sshConn)
		if err == nil {
			if wc, ok := conn.(writeCloser); ok {
				_ = wc.CloseWrite()
			}
		}
		upErr <- err
	}()

	return awaitBridgeCompletion(ctx, bridgeState{
		conn:      conn,
		onDownEOF: cfg.OnDownEOF,
		upErr:     upErr,
		downErr:   downErr,
	})
}

func copyUpstream(conn io.Writer, stdin io.Reader, sshConnection string) error {
	if sshConnection != "" {
		err := transport.ForwardClientHello(stdin, conn, func(h *protocol.ClientHello) {
			if strings.TrimSpace(h.SSHConnection) == "" {
				h.SSHConnection = sshConnection
			}
		})
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
	_, err := io.Copy(conn, stdin)
	return err
}

type bridgeState struct {
	conn      net.Conn
	onDownEOF func()
	upErr     <-chan error
	downErr   <-chan error
}

func awaitBridgeCompletion(ctx context.Context, st bridgeState) error {
	select {
	case err := <-st.downErr:
		if err == nil && st.onDownEOF != nil {
			st.onDownEOF()
			timer := time.NewTimer(bridgeHalfCloseDrainTimeout)
			select {
			case upErr := <-st.upErr:
				_ = upErr
				timer.Stop()
			case <-ctx.Done():
				timer.Stop()
			case <-timer.C:
			}
		}
		_ = st.conn.Close()
		return normalizeBridgeErr(ctx, err)
	case err := <-st.upErr:
		if err != nil {
			_ = st.conn.Close()
			downErr := <-st.downErr
			_ = downErr
			return normalizeBridgeErr(ctx, err)
		}
		if _, ok := st.conn.(writeCloser); !ok {
			_ = st.conn.Close()
		}
		select {
		case down := <-st.downErr:
			_ = st.conn.Close()
			return normalizeBridgeErr(ctx, down)
		case <-ctx.Done():
			_ = st.conn.Close()
			downErr := <-st.downErr
			_ = downErr
			return nil
		}
	case <-ctx.Done():
		_ = st.conn.Close()
		downErr := <-st.downErr
		_ = downErr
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
