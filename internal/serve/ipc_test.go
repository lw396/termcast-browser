package serve

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestIPCServerCleansUpStaleSocketRejectsDuplicateAndRemovesOnClose(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "daemon.sock")
	if err := os.WriteFile(sockPath, []byte("stale"), 0o600); err != nil {
		t.Fatalf("write stale socket file: %v", err)
	}

	srv := NewIPCServer(sockPath)
	serveCtx, stopSrv := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(serveCtx, func(_ context.Context, conn net.Conn) {
			_, _ = conn.Write([]byte("ok"))
		})
	}()

	select {
	case <-srv.Ready():
	case err := <-done:
		t.Fatalf("Serve() exited before Ready: %v", err)
	case <-ctx.Done():
		t.Fatal("timed out waiting for IPCServer Ready")
	}

	dup := NewIPCServer(sockPath)
	if err := dup.Serve(ctx, func(context.Context, net.Conn) {}); err == nil || !strings.Contains(err.Error(), "already listening") {
		t.Fatalf("duplicate IPCServer.Serve() error = %v, want already listening", err)
	}

	conn, err := DialSocket(ctx, sockPath)
	if err != nil {
		t.Fatalf("DialSocket() error = %v", err)
	}
	buf := make([]byte, 2)
	if _, err := conn.Read(buf); err != nil || string(buf) != "ok" {
		t.Fatalf("Read() = (%q, %v), want ok", string(buf), err)
	}
	_ = conn.Close()

	stopSrv()
	if err := <-done; err != nil {
		t.Fatalf("Serve() shutdown error = %v", err)
	}
	if _, err := os.Stat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("socket file %s still exists after Close: %v", sockPath, err)
	}
}
