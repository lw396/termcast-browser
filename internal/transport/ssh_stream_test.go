package transport

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/protocol"
)

func TestHandshakeRoundTrip(t *testing.T) {
	t.Run("negotiates version and codec", func(t *testing.T) {
		ctx := t.Context()
		clientConn, serverConn := net.Pipe()
		t.Cleanup(func() {
			_ = clientConn.Close()
			_ = serverConn.Close()
		})

		var serverRes HandshakeResult
		var serverErr error
		var wg sync.WaitGroup
		wg.Go(func() {
			serverRes, serverErr = ServerHandshake(ctx, serverConn, func(ch protocol.ClientHello) protocol.ServerHello {
				return protocol.ServerHello{
					Version: protocol.Version,
					Codec:   ch.Codecs[0],
				}
			})
		})

		wantClient := protocol.ClientHello{
			Version:  protocol.Version,
			Viewport: protocol.Viewport{Width: 1280, Height: 720, DeviceScaleFactor: 2},
			Codecs:   []string{"h264", "vp8"},
		}
		gotServer, err := ClientHandshake(ctx, clientConn, wantClient)
		if err != nil {
			t.Fatalf("ClientHandshake() error = %v", err)
		}
		wg.Wait()
		if serverErr != nil {
			t.Fatalf("ServerHandshake() error = %v", serverErr)
		}

		if gotServer.Version != protocol.Version || gotServer.Codec != "h264" {
			t.Fatalf("ServerHello = %+v, want version=%d codec=h264", gotServer, protocol.Version)
		}
		if serverRes.Client.Viewport != wantClient.Viewport {
			t.Fatalf("Client.Viewport = %+v, want %+v", serverRes.Client.Viewport, wantClient.Viewport)
		}
	})

	t.Run("propagates server handshake rejection", func(t *testing.T) {
		ctx := t.Context()
		clientConn, serverConn := net.Pipe()
		t.Cleanup(func() {
			_ = clientConn.Close()
			_ = serverConn.Close()
		})

		var serverErr error
		var wg sync.WaitGroup
		wg.Go(func() {
			_, serverErr = ServerHandshake(ctx, serverConn, func(_ protocol.ClientHello) protocol.ServerHello {
				return protocol.ServerHello{
					Version: protocol.Version,
					Error:   "unsupported protocol version",
				}
			})
		})

		_, err := ClientHandshake(ctx, clientConn, protocol.ClientHello{Version: 99})
		wg.Wait()
		if err == nil {
			t.Fatal("ClientHandshake() error = nil, want rejection error")
		}
		if serverErr == nil {
			t.Fatal("ServerHandshake() error = nil, want rejection error")
		}
	})
}

func TestStreamSessionControlAndVideo(t *testing.T) {
	ctx := t.Context()
	clientConn, serverConn := net.Pipe()

	var wg sync.WaitGroup
	wg.Go(func() {
		_, _ = ServerHandshake(ctx, serverConn, func(_ protocol.ClientHello) protocol.ServerHello {
			return protocol.ServerHello{Version: protocol.Version, Codec: "h264"}
		})
	})

	if _, err := ClientHandshake(ctx, clientConn, protocol.ClientHello{
		Version: protocol.Version,
		Codecs:  []string{"h264"},
	}); err != nil {
		t.Fatalf("ClientHandshake() error = %v", err)
	}
	wg.Wait()

	clientSess := NewStreamSession(clientConn, clientConn, clientConn)
	serverSess := NewStreamSession(serverConn, serverConn, serverConn)
	t.Cleanup(func() {
		_ = clientSess.Close()
		_ = serverSess.Close()
	})

	wantCtrl := protocol.ControlMessage{
		Type:   protocol.MessageTypeResize,
		Resize: &protocol.ResizeEvent{Width: 1024, Height: 768, DeviceScaleFactor: 1.5},
	}
	if err := clientSess.SendControl(ctx, wantCtrl); err != nil {
		t.Fatalf("client SendControl() error = %v", err)
	}
	gotCtrl, err := serverSess.RecvControl(ctx)
	if err != nil {
		t.Fatalf("server RecvControl() error = %v", err)
	}
	if gotCtrl.Type != wantCtrl.Type || gotCtrl.Resize == nil || *gotCtrl.Resize != *wantCtrl.Resize {
		t.Fatalf("server RecvControl() = %+v, want %+v", gotCtrl, wantCtrl)
	}

	wantState := protocol.ControlMessage{
		Type: protocol.MessageTypeWorkspaceState,
		WorkspaceState: &protocol.WorkspaceState{
			FocusedPageID: "page-1",
		},
	}
	if err := serverSess.SendControl(ctx, wantState); err != nil {
		t.Fatalf("server SendControl() error = %v", err)
	}
	gotState, err := clientSess.RecvControl(ctx)
	if err != nil {
		t.Fatalf("client RecvControl() error = %v", err)
	}
	if gotState.WorkspaceState == nil || gotState.WorkspaceState.FocusedPageID != "page-1" {
		t.Fatalf("client RecvControl() = %+v, want page-1", gotState)
	}

	wantPkt := VideoPacket{
		Codec:     "h264",
		Data:      []byte{0x00, 0x00, 0x00, 0x01, 0x67, 0x42, 0xe0, 0x1f},
		Timestamp: 33 * time.Millisecond,
		KeyFrame:  true,
	}
	if err := serverSess.SendVideo(ctx, wantPkt); err != nil {
		t.Fatalf("server SendVideo() error = %v", err)
	}
	gotPkt, err := clientSess.RecvVideo(ctx)
	if err != nil {
		t.Fatalf("client RecvVideo() error = %v", err)
	}
	if gotPkt.Codec != wantPkt.Codec || gotPkt.Timestamp != wantPkt.Timestamp || gotPkt.KeyFrame != wantPkt.KeyFrame || !bytes.Equal(gotPkt.Data, wantPkt.Data) {
		t.Fatalf("RecvVideo() = %+v, want %+v", gotPkt, wantPkt)
	}
}

func TestStreamSessionVideoBackpressureDropsOldFrames(t *testing.T) {
	t.Run("slow video receiver never blocks control messages", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		clientConn, serverConn := net.Pipe()
		clientSess := NewStreamSession(clientConn, clientConn, clientConn)
		serverSess := NewStreamSession(serverConn, serverConn, serverConn)
		t.Cleanup(func() {
			_ = clientSess.Close()
			_ = serverSess.Close()
		})

		const totalFrames = 64
		for i := range totalFrames {
			if err := serverSess.SendVideo(ctx, makeSeqPacket(i)); err != nil {
				t.Fatalf("SendVideo(%d) error = %v", i, err)
			}
		}

		wantCtrl := protocol.ControlMessage{
			Type: protocol.MessageTypeNavigate,
			Navigate: &protocol.NavigateEvent{
				Action: protocol.NavigateURL,
				URL:    "https://example.com",
			},
		}
		if err := serverSess.SendControl(ctx, wantCtrl); err != nil {
			t.Fatalf("SendControl() error = %v", err)
		}

		gotCtrl, err := clientSess.RecvControl(ctx)
		if err != nil {
			t.Fatalf("RecvControl() error = %v", err)
		}
		if gotCtrl.Navigate == nil || gotCtrl.Navigate.URL != "https://example.com" {
			t.Fatalf("RecvControl() = %+v, want https://example.com", gotCtrl)
		}

		pkt, err := clientSess.RecvVideo(ctx)
		if err != nil {
			t.Fatalf("RecvVideo() error = %v", err)
		}
		seq := packetSeq(pkt)
		if seq == 0 {
			t.Fatalf("expected old video frames to be dropped under backpressure, got first frame seq=%d", seq)
		}
	})

	t.Run("slow writer drops queued old video and prioritizes control", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		pr, pw := io.Pipe()
		br, bw := io.Pipe()
		gate := newGatedWriter(pw)
		clientSess := NewStreamSession(pr, io.Discard, pr)
		serverSess := NewStreamSession(br, gate, multiCloser{pw, bw})
		t.Cleanup(func() {
			gate.Release()
			_ = clientSess.Close()
			_ = serverSess.Close()
		})

		gate.Block()
		for i := range 40 {
			if err := serverSess.SendVideo(ctx, makeSeqPacket(i)); err != nil {
				t.Fatalf("SendVideo(%d) error = %v", i, err)
			}
		}

		ctrlSent := make(chan error, 1)
		go func() {
			ctrlSent <- serverSess.SendControl(ctx, protocol.ControlMessage{
				Type:   protocol.MessageTypeTakeover,
				Takeover: &protocol.TakeoverEvent{Space: "agent", Paused: true},
			})
		}()

		// Give SendControl a brief moment to enqueue before releasing the writer.
		gate.WaitBlocked(ctx)
		gate.Release()

		if err := <-ctrlSent; err != nil {
			t.Fatalf("SendControl() error = %v", err)
		}

		gotCtrl, err := clientSess.RecvControl(ctx)
		if err != nil {
			t.Fatalf("RecvControl() error = %v", err)
		}
		if gotCtrl.Takeover == nil || !gotCtrl.Takeover.Paused {
			t.Fatalf("RecvControl() = %+v, want takeover paused=true", gotCtrl)
		}

		var receivedCount int
		var lastSeq int
		for {
			readCtx, readCancel := context.WithTimeout(ctx, 100*time.Millisecond)
			pkt, err := clientSess.RecvVideo(readCtx)
			readCancel()
			if errors.Is(err, context.DeadlineExceeded) {
				break
			}
			if err != nil {
				t.Fatalf("RecvVideo() error = %v", err)
			}
			receivedCount++
			lastSeq = packetSeq(pkt)
		}
		if receivedCount == 0 || receivedCount >= 40 {
			t.Fatalf("received %d video frames, want 0 < count < 40 (old frames dropped)", receivedCount)
		}
		if lastSeq != 39 {
			t.Fatalf("last received video frame seq = %d, want 39", lastSeq)
		}
	})
}

func TestStreamSessionDrainsBufferedControlOnEOF(t *testing.T) {
	ctx := t.Context()
	clientConn, serverConn := net.Pipe()
	clientSess := NewStreamSession(clientConn, clientConn, clientConn)
	serverSess := NewStreamSession(serverConn, serverConn, serverConn)
	t.Cleanup(func() {
		_ = clientSess.Close()
		_ = serverSess.Close()
	})

	if err := serverSess.SendControl(ctx, protocol.ControlMessage{
		Type: protocol.MessageTypeNavigate,
		Navigate: &protocol.NavigateEvent{
			Action: protocol.NavigateReload,
		},
	}); err != nil {
		t.Fatalf("SendControl() error = %v", err)
	}
	if err := serverSess.Close(); err != nil {
		t.Fatalf("server Close() error = %v", err)
	}

	got, err := clientSess.RecvControl(ctx)
	if err != nil {
		t.Fatalf("RecvControl() error = %v, want buffered message", err)
	}
	if got.Navigate == nil || got.Navigate.Action != protocol.NavigateReload {
		t.Fatalf("RecvControl() = %+v, want reload", got)
	}

	_, err = clientSess.RecvControl(ctx)
	if err == nil {
		t.Fatal("second RecvControl() error = nil, want EOF/closed error")
	}
}

func makeSeqPacket(seq int) VideoPacket {
	payload := make([]byte, 8)
	binary.BigEndian.PutUint64(payload, uint64(seq))
	return VideoPacket{
		Codec:     "h264",
		Data:      payload,
		Timestamp: time.Duration(seq) * time.Millisecond,
		KeyFrame:  seq%10 == 0,
	}
}

func packetSeq(pkt VideoPacket) int {
	return int(binary.BigEndian.Uint64(pkt.Data))
}

type multiCloser []io.Closer

func (m multiCloser) Close() error {
	var errs []error
	for _, c := range m {
		errs = append(errs, c.Close())
	}
	return errors.Join(errs...)
}

type gatedWriter struct {
	w       io.Writer
	mu      sync.Mutex
	blocked bool
	release chan struct{}
	entered chan struct{}
	once    sync.Once
}

func newGatedWriter(w io.Writer) *gatedWriter {
	return &gatedWriter{
		w:       w,
		release: make(chan struct{}),
		entered: make(chan struct{}),
	}
}

func (g *gatedWriter) Block() {
	g.mu.Lock()
	g.blocked = true
	g.mu.Unlock()
}

func (g *gatedWriter) WaitBlocked(ctx context.Context) {
	select {
	case <-g.entered:
	case <-ctx.Done():
	}
}

func (g *gatedWriter) Release() {
	g.mu.Lock()
	if g.blocked {
		g.blocked = false
		close(g.release)
	}
	g.mu.Unlock()
}

func (g *gatedWriter) Write(p []byte) (int, error) {
	g.mu.Lock()
	blocked := g.blocked
	release := g.release
	g.mu.Unlock()

	if blocked {
		g.once.Do(func() { close(g.entered) })
		<-release
	}
	return g.w.Write(p)
}
