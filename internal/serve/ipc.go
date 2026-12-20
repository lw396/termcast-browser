package serve

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

const socketProbeTimeout = 200 * time.Millisecond

func errAlreadyListening(socketPath string) error {
	return fmt.Errorf("host daemon already listening on %s", socketPath)
}

func DefaultSocketPath() string {
	if runtimeDir := os.Getenv("XDG_RUNTIME_DIR"); runtimeDir != "" {
		return filepath.Join(runtimeDir, "termcast-browser.sock")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("termcast-browser-%d.sock", os.Getuid()))
}

func DefaultProfileDir() string {
	if dataHome := os.Getenv("XDG_DATA_HOME"); dataHome != "" {
		return filepath.Join(dataHome, "termcast-browser", "profile")
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), fmt.Sprintf("termcast-browser-%d-profile", os.Getuid()))
	}
	return filepath.Join(homeDir, ".local", "share", "termcast-browser", "profile")
}

type SessionHandler func(ctx context.Context, conn net.Conn)

type IPCServer struct {
	socketPath string

	ready     chan struct{}
	readyOnce sync.Once

	mu       sync.Mutex
	listener net.Listener
	lockFile *os.File
	closed   atomic.Bool
}

func NewIPCServer(socketPath string) *IPCServer {
	return &IPCServer{
		socketPath: socketPath,
		ready:      make(chan struct{}),
	}
}

func (s *IPCServer) Ready() <-chan struct{} {
	return s.ready
}

func (s *IPCServer) Serve(ctx context.Context, handler SessionHandler) error {
	ln, err := s.listen(ctx)
	if err != nil {
		return err
	}
	defer s.cleanupListener(ln)

	stopCancel := context.AfterFunc(ctx, func() {
		_ = s.Close()
	})
	defer stopCancel()

	var wg sync.WaitGroup
	for {
		conn, err := ln.Accept()
		if err != nil {
			wg.Wait()
			if s.closed.Load() || ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("accept unix socket: %w", err)
		}

		wg.Go(func() {
			defer conn.Close()
			handler(ctx, conn)
		})
	}
}

func (s *IPCServer) Close() error {
	s.closed.Store(true)

	s.mu.Lock()
	ln := s.listener
	s.mu.Unlock()

	if ln != nil {
		return ln.Close()
	}
	return nil
}

func (s *IPCServer) listen(ctx context.Context) (net.Listener, error) {
	lockFile, err := lockSocketPath(s.socketPath)
	if err != nil {
		return nil, err
	}

	if err := removeStaleSocket(s.socketPath); err != nil {
		unlockSocketFile(lockFile)
		return nil, err
	}

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "unix", s.socketPath)
	if err != nil {
		unlockSocketFile(lockFile)
		return nil, fmt.Errorf("listen unix socket %s: %w", s.socketPath, err)
	}
	if err := os.Chmod(s.socketPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(s.socketPath)
		unlockSocketFile(lockFile)
		return nil, fmt.Errorf("chmod unix socket %s: %w", s.socketPath, err)
	}

	s.mu.Lock()
	if s.closed.Load() {
		s.mu.Unlock()
		_ = ln.Close()
		_ = os.Remove(s.socketPath)
		unlockSocketFile(lockFile)
		return nil, net.ErrClosed
	}
	s.listener = ln
	s.lockFile = lockFile
	s.mu.Unlock()
	s.readyOnce.Do(func() { close(s.ready) })
	return ln, nil
}

func (s *IPCServer) cleanupListener(ln net.Listener) {
	s.mu.Lock()
	owned := s.listener == ln
	var lockFile *os.File
	if owned {
		s.listener = nil
		lockFile = s.lockFile
		s.lockFile = nil
	}
	s.mu.Unlock()

	if !owned {
		return
	}
	_ = ln.Close()
	_ = os.Remove(s.socketPath)
	unlockSocketFile(lockFile)
}

func removeStaleSocket(socketPath string) error {
	if _, err := os.Stat(socketPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat socket %s: %w", socketPath, err)
	}

	probe, err := net.DialTimeout("unix", socketPath, socketProbeTimeout)
	if err == nil {
		_ = probe.Close()
		return errAlreadyListening(socketPath)
	}
	if err := os.Remove(socketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale socket %s: %w", socketPath, err)
	}
	return nil
}

func DialSocket(ctx context.Context, socketPath string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", socketPath)
}
