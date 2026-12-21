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

func TestHandshakeNegotiatesVersionAndCodec(t *testing.T) {
	ctx := t.Context()
	clientConn, serverConn := newPipePair(t)

	var serverRes HandshakeResult
	var serverErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		serverRes, serverErr = ServerHandshake(ctx, serverConn, func(ch protocol.ClientHello) protocol.ServerHello {
			return protocol.ServerHello{Version: protocol.Version, Codec: ch.Codecs[0]}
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
}

func TestHandshakePropagatesServerRejection(t *testing.T) {
	ctx := t.Context()
	clientConn, serverConn := newPipePair(t)

	var serverErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		_, serverErr = ServerHandshake(ctx, serverConn, func(_ protocol.ClientHello) protocol.ServerHello {
			return protocol.ServerHello{Version: protocol.Version, Error: "unsupported protocol version"}
		})
	})

	_, clientErr := ClientHandshake(ctx, clientConn, protocol.ClientHello{Version: 99})
	wg.Wait()
	if clientErr == nil || serverErr == nil {
		t.Fatalf("errors = (%v, %v), want both non-nil", clientErr, serverErr)
	}
}

func TestStreamSessionControlAndVideo(t *testing.T) {
	ctx := t.Context()
	clientSess, serverSess := newHandshakedSessions(t, ctx)

	wantResize := protocol.ControlMessage{
		Type:   protocol.MessageTypeResize,
		Resize: &protocol.ResizeEvent{Width: 1024, Height: 768, DeviceScaleFactor: 1.5},
	}
	if err := clientSess.SendControl(ctx, wantResize); err != nil {
		t.Fatalf("client SendControl() error = %v", err)
	}
	gotResize, err := serverSess.RecvControl(ctx)
	if err != nil || gotResize.Resize == nil || *gotResize.Resize != *wantResize.Resize {
		t.Fatalf("server RecvControl() = %+v, err = %v", gotResize, err)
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

func TestStreamSessionSlowReceiverDropsOldVideo(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	clientConn, serverConn := newPipePair(t)
	clientSess := NewStreamSession(clientConn)
	serverSess := NewStreamSession(serverConn)
	t.Cleanup(func() {
		_ = clientSess.Close()
		_ = serverSess.Close()
	})

	for i := range 64 {
		if err := serverSess.SendVideo(ctx, makeSeqPacket(i)); err != nil {
			t.Fatalf("SendVideo(%d) error = %v", i, err)
		}
	}
	if err := serverSess.SendControl(ctx, protocol.ControlMessage{
		Type:     protocol.MessageTypeNavigate,
		Navigate: &protocol.NavigateEvent{Action: protocol.NavigateURL, URL: "https://example.com"},
	}); err != nil {
		t.Fatalf("SendControl() error = %v", err)
	}

	gotCtrl, err := clientSess.RecvControl(ctx)
	if err != nil || gotCtrl.Navigate == nil || gotCtrl.Navigate.URL != "https://example.com" {
		t.Fatalf("RecvControl() = %+v, err = %v", gotCtrl, err)
	}

	received, lastSeq := drainReceivedVideoUntil(t, ctx, clientSess, 63)
	if received == 0 || received >= 64 || lastSeq != 63 {
		t.Fatalf("received=%d lastSeq=%d, want 0<received<64 and lastSeq=63", received, lastSeq)
	}
}

func TestStreamSessionSlowWriterDropsOldVideoAndPrioritizesControl(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	pr, pw := io.Pipe()
	br, bw := io.Pipe()
	gate := newGatedWriter(pw)
	clientSess := NewStreamSession(splitRWC{pr, io.Discard, pr})
	serverSess := NewStreamSession(splitRWC{br, gate, multiCloser{pw, bw}})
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
			Type:     protocol.MessageTypeTakeover,
			Takeover: &protocol.TakeoverEvent{Space: "agent", Paused: true},
		})
	}()

	gate.WaitBlocked(ctx)
	gate.Release()

	if err := <-ctrlSent; err != nil {
		t.Fatalf("SendControl() error = %v", err)
	}
	gotCtrl, err := clientSess.RecvControl(ctx)
	if err != nil || gotCtrl.Takeover == nil || !gotCtrl.Takeover.Paused {
		t.Fatalf("RecvControl() = %+v, err = %v", gotCtrl, err)
	}

	received, lastSeq := drainReceivedVideoUntil(t, ctx, clientSess, 39)
	if received == 0 || received >= 40 || lastSeq != 39 {
		t.Fatalf("received=%d lastSeq=%d, want 0<received<40 and lastSeq=39", received, lastSeq)
	}
}

func TestStreamSessionLargeRawVideoPacket(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	clientSess, serverSess := newHandshakedSessions(t, ctx)

	// Exceeds legacy 16 MiB limit to ensure 4K/HiDPI raw RGBA frames transfer cleanly.
	payload := make([]byte, 20<<20)
	payload[0] = 0xAA
	payload[len(payload)-1] = 0x55

	if err := serverSess.SendVideo(ctx, VideoPacket{
		Codec:     "raw",
		Data:      payload,
		Timestamp: 16 * time.Millisecond,
		KeyFrame:  true,
	}); err != nil {
		t.Fatalf("SendVideo(large raw) error = %v", err)
	}

	got, err := clientSess.RecvVideo(ctx)
	if err != nil {
		t.Fatalf("RecvVideo(large raw) error = %v", err)
	}
	if got.Codec != "raw" || len(got.Data) != len(payload) || got.Data[0] != 0xAA || got.Data[len(got.Data)-1] != 0x55 {
		t.Fatalf("RecvVideo(large raw) = codec:%q len:%d, want codec:raw len:%d", got.Codec, len(got.Data), len(payload))
	}
}

func TestStreamSessionSendVideoFailsWhenClosed(t *testing.T) {
	clientConn, serverConn := newPipePair(t)
	sess := NewStreamSession(clientConn)
	_ = serverConn.Close()
	_ = sess.Close()

	if err := sess.SendVideo(t.Context(), makeSeqPacket(1)); err == nil {
		t.Fatal("SendVideo() on closed session = nil, want error")
	}
}

func TestStreamSessionDrainsBufferedControlOnEOF(t *testing.T) {
	ctx := t.Context()
	clientConn, serverConn := newPipePair(t)
	clientSess := NewStreamSession(clientConn)
	serverSess := NewStreamSession(serverConn)
	t.Cleanup(func() {
		_ = clientSess.Close()
		_ = serverSess.Close()
	})

	if err := serverSess.SendControl(ctx, protocol.ControlMessage{
		Type:     protocol.MessageTypeNavigate,
		Navigate: &protocol.NavigateEvent{Action: protocol.NavigateReload},
	}); err != nil {
		t.Fatalf("SendControl() error = %v", err)
	}
	_ = serverSess.Close()

	got, err := clientSess.RecvControl(ctx)
	if err != nil || got.Navigate == nil || got.Navigate.Action != protocol.NavigateReload {
		t.Fatalf("RecvControl() = %+v, err = %v", got, err)
	}
	if _, err := clientSess.RecvControl(ctx); err == nil {
		t.Fatal("second RecvControl() error = nil, want EOF/closed")
	}
}

func newPipePair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() {
		_ = a.Close()
		_ = b.Close()
	})
	return a, b
}

func newHandshakedSessions(t *testing.T, ctx context.Context) (*StreamSession, *StreamSession) {
	t.Helper()
	clientConn, serverConn := newPipePair(t)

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

	clientSess := NewStreamSession(clientConn)
	serverSess := NewStreamSession(serverConn)
	t.Cleanup(func() {
		_ = clientSess.Close()
		_ = serverSess.Close()
	})
	return clientSess, serverSess
}

func drainReceivedVideoUntil(t *testing.T, ctx context.Context, sess *StreamSession, targetSeq int) (int, int) {
	t.Helper()
	var count, lastSeq int
	for {
		pkt, err := sess.RecvVideo(ctx)
		if err != nil {
			t.Fatalf("RecvVideo() error = %v (count=%d lastSeq=%d)", err, count, lastSeq)
		}
		count++
		lastSeq = packetSeq(pkt)
		if lastSeq == targetSeq {
			return count, lastSeq
		}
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

type splitRWC struct {
	io.Reader
	io.Writer
	io.Closer
}

func TestStreamSessionVideoSendStatsTracksBacklogAndDrops(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	clientR, serverW := io.Pipe()
	serverR, clientW := io.Pipe()
	gate := newGatedWriter(serverW)

	serverSess := NewStreamSession(&splitRWC{
		Reader: serverR,
		Writer: gate,
		Closer: multiCloser{serverR, serverW},
	})
	clientSess := NewStreamSession(&splitRWC{
		Reader: clientR,
		Writer: clientW,
		Closer: multiCloser{clientR, clientW},
	})
	defer serverSess.Close()
	defer clientSess.Close()

	gate.Block()
	if err := serverSess.SendVideo(ctx, makeSeqPacket(1)); err != nil {
		t.Fatalf("SendVideo(1) error = %v", err)
	}
	gate.WaitBlocked(ctx)

	// Overflow videoOut queue while writer is blocked.
	for seq := 2; seq <= defaultVideoQueueSize+6; seq++ {
		pkt := makeSeqPacket(seq)
		pkt.KeyFrame = false
		if err := serverSess.SendVideo(ctx, pkt); err != nil {
			t.Fatalf("SendVideo(%d) error = %v", seq, err)
		}
	}

	var provider VideoSendStatsProvider = serverSess
	stats := provider.VideoSendStats()
	if stats.QueueCapacity <= 0 || stats.QueuedFrames > stats.QueueCapacity {
		t.Fatalf("unexpected VideoSendStats = %+v", stats)
	}
	if stats.QueuedFrames == 0 {
		t.Fatalf("QueuedFrames = 0 while blocked, want > 0")
	}
	if stats.DroppedFrames == 0 {
		t.Fatalf("DroppedFrames = 0 after overflow, want > 0")
	}

	gate.Release()
}

func TestStreamSessionInterFrameOverflowDropsOrphanedPFramesAndSignalsPLI(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	clientConn, serverConn := newPipePair(t)
	clientSess := NewStreamSession(clientConn)
	serverSess := NewStreamSession(serverConn)
	t.Cleanup(func() {
		_ = clientSess.Close()
		_ = serverSess.Close()
	})

	// Send initial keyframe + enough paced P-frames so server writer flushes them into client's videoIn queue until it overflows.
	if err := serverSess.SendVideo(ctx, VideoPacket{Codec: "h264", Data: []byte("k0"), KeyFrame: true}); err != nil {
		t.Fatalf("SendVideo(k0) error = %v", err)
	}
	for i := range defaultVideoQueueSize + 6 {
		if err := serverSess.SendVideo(ctx, VideoPacket{
			Codec:     "h264",
			Data:      []byte{byte(i + 1)},
			Timestamp: time.Duration(i+1) * time.Millisecond,
		}); err != nil {
			t.Fatalf("SendVideo(p%d) error = %v", i+1, err)
		}
		time.Sleep(2 * time.Millisecond)
	}

	select {
	case <-clientSess.VideoDrops():
	case <-time.After(2 * time.Second):
		t.Fatal("expected StreamSession.VideoDrops() PLI signal on H.264 overflow")
	}

	// Drain all pre-drop packets; no orphaned P-frame sent after overflow may arrive before next KeyFrame.
	if err := serverSess.SendVideo(ctx, VideoPacket{Codec: "h264", Data: []byte("orphan")}); err != nil {
		t.Fatalf("SendVideo(orphan) error = %v", err)
	}
	if err := serverSess.SendVideo(ctx, VideoPacket{Codec: "h264", Data: []byte("k-recover"), KeyFrame: true}); err != nil {
		t.Fatalf("SendVideo(k-recover) error = %v", err)
	}

	for {
		pkt, err := clientSess.RecvVideo(ctx)
		if err != nil {
			t.Fatalf("RecvVideo() error = %v", err)
		}
		if string(pkt.Data) == "orphan" {
			t.Fatal("received orphaned H.264 P-frame after overflow before recovery KeyFrame")
		}
		if string(pkt.Data) == "k-recover" {
			return
		}
	}
}
