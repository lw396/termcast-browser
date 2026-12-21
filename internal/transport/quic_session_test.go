package transport

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/quic-go/quic-go"
)

func TestQUICSessionControlAndIndependentVideoStreams(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	client, server := newQUICSessionPair(t, nil, nil)

	// Reliable ordered control messages on persistent bidi stream.
	for i := range 10 {
		msg := protocol.ControlMessage{
			Type:   protocol.MessageTypeResize,
			Resize: &protocol.ResizeEvent{Width: 640 + i, Height: 480},
		}
		if err := client.SendControl(ctx, msg); err != nil {
			t.Fatalf("SendControl(%d) error = %v", i, err)
		}
	}
	for i := range 10 {
		got, err := server.RecvControl(ctx)
		if err != nil {
			t.Fatalf("RecvControl(%d) error = %v", i, err)
		}
		if got.Resize == nil || got.Resize.Width != 640+i {
			t.Fatalf("control[%d] = %+v, want width=%d", i, got, 640+i)
		}
	}

	// Video frames over independent uni streams.
	payload := bytes.Repeat([]byte{0xab}, 64<<10)
	if err := server.SendVideo(ctx, VideoPacket{
		Codec:     "h264",
		Data:      payload,
		Timestamp: 42 * time.Millisecond,
		KeyFrame:  true,
	}); err != nil {
		t.Fatalf("SendVideo() error = %v", err)
	}

	gotPkt, err := client.RecvVideo(ctx)
	if err != nil {
		t.Fatalf("RecvVideo() error = %v", err)
	}
	if gotPkt.Codec != "h264" || !gotPkt.KeyFrame || gotPkt.Timestamp != 42*time.Millisecond || !bytes.Equal(gotPkt.Data, payload) {
		t.Fatalf("got VideoPacket codec=%q key=%v ts=%v len=%d", gotPkt.Codec, gotPkt.KeyFrame, gotPkt.Timestamp, len(gotPkt.Data))
	}
}

func TestQUICSessionCancelsSupersededStaleVideoWithoutBlockingControl(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// Constrain client's stream flow-control window so large frames stall in-flight
	// when a newer frame arrives, exercising CancelWrite on the superseded uni stream.
	clientCfg := DefaultQUICConfig()
	clientCfg.InitialStreamReceiveWindow = 1024
	clientCfg.MaxStreamReceiveWindow = 1024
	clientCfg.InitialConnectionReceiveWindow = 2048
	clientCfg.MaxConnectionReceiveWindow = 2048

	client, server := newQUICSessionPair(t, clientCfg, nil)

	largeStale := bytes.Repeat([]byte{0x11}, 512<<10)
	// Blast several stale non-keyframes followed by a fresh compact keyframe.
	for i := range 5 {
		if err := server.SendVideo(ctx, VideoPacket{
			Codec:     "h264",
			Data:      largeStale,
			Timestamp: time.Duration(i+1) * time.Millisecond,
			KeyFrame:  false,
		}); err != nil {
			t.Fatalf("SendVideo(stale %d) error = %v", i, err)
		}
	}

	freshKey := []byte("fresh-keyframe-payload")
	if err := server.SendVideo(ctx, VideoPacket{
		Codec:     "h264",
		Data:      freshKey,
		Timestamp: 999 * time.Millisecond,
		KeyFrame:  true,
	}); err != nil {
		t.Fatalf("SendVideo(fresh) error = %v", err)
	}

	// Control stream must stay completely unblocked despite video backpressure/cancellation.
	if err := client.SendControl(ctx, protocol.ControlMessage{
		Type:            protocol.MessageTypeRequestKeyFrame,
		RequestKeyFrame: &protocol.KeyFrameRequest{Reason: "test"},
	}); err != nil {
		t.Fatalf("SendControl(PLI) error = %v", err)
	}
	gotCtrl, err := server.RecvControl(ctx)
	if err != nil || gotCtrl.Type != protocol.MessageTypeRequestKeyFrame {
		t.Fatalf("server.RecvControl() = (%+v, %v), want request_keyframe", gotCtrl, err)
	}

	// Client must receive the fresh keyframe and a video-drop notification from the canceled stream.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		readCtx, readCancel := context.WithTimeout(ctx, 2*time.Second)
		pkt, err := client.RecvVideo(readCtx)
		readCancel()
		if err != nil {
			t.Fatalf("client.RecvVideo() error = %v", err)
		}
		if pkt.KeyFrame && bytes.Equal(pkt.Data, freshKey) {
			select {
			case <-client.VideoDrops():
			case <-time.After(1 * time.Second):
				t.Fatal("expected VideoDrops() notification after stale stream cancellation")
			}
			return
		}
	}
	t.Fatal("timed out waiting for fresh keyframe after canceling superseded stale frames")
}

func TestQUICSessionPeerCloseNormalizesToEOF(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	client, server := newQUICSessionPair(t, nil, nil)
	if err := server.Close(); err != nil {
		t.Fatalf("server.Close() error = %v", err)
	}

	_, err := client.RecvControl(ctx)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("client.RecvControl() after peer Close() = %v, want io.EOF", err)
	}
}

func newQUICSessionPair(t *testing.T, clientCfg, serverCfg *quic.Config) (*QUICSession, *QUICSession) {
	t.Helper()
	cert, err := GenerateQUICCertificate()
	if err != nil {
		t.Fatalf("GenerateQUICCertificate() error = %v", err)
	}
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("ListenUDP() error = %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })

	if serverCfg == nil {
		serverCfg = DefaultQUICConfig()
	}
	listener, err := quic.Listen(pc, ServerQUICTLSConfig(cert.TLSCert), serverCfg)
	if err != nil {
		t.Fatalf("quic.Listen() error = %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	serverSessCh := make(chan *QUICSession, 1)
	serverErrCh := make(chan error, 1)
	go func() {
		conn, err := listener.Accept(ctx)
		if err != nil {
			serverErrCh <- err
			return
		}
		if err := AcceptQUICAuth(ctx, conn, func(string) (QUICUpgradeHooks, error) {
			return QUICUpgradeHooks{
				Commit: func(sess *QUICSession) error {
					serverSessCh <- sess
					return nil
				},
			}, nil
		}); err != nil {
			serverErrCh <- err
		}
	}()

	pending, err := DialQUIC(ctx, QUICDialConfig{
		Addr:       pc.LocalAddr().String(),
		SPKISHA256: cert.SPKISHA256,
		Token:      "pair-token",
		QUICConfig: clientCfg,
	})
	if err != nil {
		t.Fatalf("DialQUIC() error = %v", err)
	}
	clientSess, err := pending.Commit(ctx)
	if err != nil {
		t.Fatalf("Commit() error = %v", err)
	}
	t.Cleanup(func() { _ = clientSess.Close() })

	select {
	case err := <-serverErrCh:
		t.Fatalf("server AcceptQUICAuth() error = %v", err)
	case serverSess := <-serverSessCh:
		t.Cleanup(func() { _ = serverSess.Close() })
		return clientSess, serverSess
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for server QUICSession")
	}
	return nil, nil
}

func TestQUICSessionLateKeyFrameStillDetectsMissingSubsequentPFrame(t *testing.T) {
	s := &QUICSession{
		videoIn:    make(chan VideoPacket, 4),
		videoDrops: make(chan struct{}, 1),
		done:       make(chan struct{}),
	}

	// Prior GOP ends at seq=10, P2(12) arrives before K1(11), then P3(13) arrives.
	s.deliverInboundVideo(10, VideoPacket{Codec: "h264", Data: []byte("k10"), KeyFrame: true})
	<-s.videoIn

	s.deliverInboundVideo(12, VideoPacket{Codec: "h264", Data: []byte("p12"), KeyFrame: false})
	if len(s.videoIn) != 0 {
		t.Fatal("gap P-frame p12 should have been dropped")
	}
	<-s.videoDrops

	s.deliverInboundVideo(11, VideoPacket{Codec: "h264", Data: []byte("k11"), KeyFrame: true})
	got := <-s.videoIn
	if string(got.Data) != "k11" {
		t.Fatalf("late keyframe = %q, want k11", string(got.Data))
	}

	s.deliverInboundVideo(13, VideoPacket{Codec: "h264", Data: []byte("p13"), KeyFrame: false})
	if len(s.videoIn) != 0 {
		t.Fatal("p13 with missing p12 after k11 should have been dropped, not delivered")
	}
	select {
	case <-s.videoDrops:
	default:
		t.Fatal("expected videoDrops notification for missing p12 before p13")
	}
}

func TestQUICSessionPNGDeliveryInOrderAndDropsStaleOutOfOrderPNG(t *testing.T) {
	s := &QUICSession{
		videoIn:    make(chan VideoPacket, 8),
		videoDrops: make(chan struct{}, 1),
		done:       make(chan struct{}),
	}

	// In-order H.264 -> PNG -> H.264 P-frame delivers cleanly without false gap drops.
	s.deliverInboundVideo(1, VideoPacket{Codec: "h264", Data: []byte("k1"), KeyFrame: true})
	s.deliverInboundVideo(2, VideoPacket{Codec: "h264", Data: []byte("p2"), KeyFrame: false})
	s.deliverInboundVideo(3, VideoPacket{Codec: "png", Data: []byte("png3"), KeyFrame: true})
	s.deliverInboundVideo(4, VideoPacket{Codec: "h264", Data: []byte("p4"), KeyFrame: false})

	want := []string{"k1", "p2", "png3", "p4"}
	for _, w := range want {
		if len(s.videoIn) == 0 {
			t.Fatalf("missing expected packet %q", w)
		}
		got := <-s.videoIn
		if string(got.Data) != w {
			t.Fatalf("in-order packet = %q, want %q", string(got.Data), w)
		}
	}
	select {
	case <-s.videoDrops:
		t.Fatal("unexpected videoDrop during in-order H.264 + PNG stream")
	default:
	}

	// Out-of-order delayed PNG (seq=5) arriving after newer H.264 frame (seq=6) must be dropped.
	s.deliverInboundVideo(6, VideoPacket{Codec: "h264", Data: []byte("p6"), KeyFrame: false})
	select {
	case <-s.videoDrops:
	default:
		t.Fatal("expected videoDrop for gap at seq=5")
	}
	s.deliverInboundVideo(5, VideoPacket{Codec: "png", Data: []byte("stale-png5"), KeyFrame: true})
	if len(s.videoIn) != 0 {
		got := <-s.videoIn
		t.Fatalf("stale delayed PNG was delivered: %+v", got)
	}
}

func TestQUICSessionPNGGapBreaksInterFrameGOPAndBlocksStaleKeyFrame(t *testing.T) {
	s := &QUICSession{
		videoIn:    make(chan VideoPacket, 8),
		videoDrops: make(chan struct{}, 1),
		done:       make(chan struct{}),
	}

	// Dropped P-frame seq=2 before PNG seq=3: PNG still delivers, but subsequent P-frame seq=4 must drop.
	s.deliverInboundVideo(1, VideoPacket{Codec: "h264", Data: []byte("k1"), KeyFrame: true})
	<-s.videoIn
	s.deliverInboundVideo(3, VideoPacket{Codec: "png", Data: []byte("png3"), KeyFrame: true})
	got := <-s.videoIn
	if string(got.Data) != "png3" {
		t.Fatalf("expected png3 to deliver across gap, got %q", string(got.Data))
	}
	select {
	case <-s.videoDrops:
	default:
		t.Fatal("expected videoDrop when gap occurred before png3")
	}

	// Delayed keyframe seq=2 arriving after newer PNG seq=3 must be dropped.
	s.deliverInboundVideo(2, VideoPacket{Codec: "h264", Data: []byte("stale-k2"), KeyFrame: true})
	if len(s.videoIn) != 0 {
		t.Fatalf("stale keyframe k2 overwrote newer png3")
	}

	// Dependent P-frame seq=4 must be dropped because seq=2 was missing.
	s.deliverInboundVideo(4, VideoPacket{Codec: "h264", Data: []byte("p4"), KeyFrame: false})
	if len(s.videoIn) != 0 {
		t.Fatalf("dependent p4 delivered despite dropped seq=2 before png3")
	}
}

func TestGOPVideoGatePNGEvictionBreaksInterFrameGOP(t *testing.T) {
	var gate gopVideoGate
	ch := make(chan VideoPacket, 1)
	done := make(chan struct{})
	target := videoEnqueueTarget{ch: ch, done: done}

	if err := gate.enqueue(t.Context(), target, VideoPacket{Codec: "h264", Data: []byte("k1"), KeyFrame: true}); err != nil {
		t.Fatalf("enqueue(k1) error = %v", err)
	}
	// Enqueue PNG into full 1-slot queue, evicting k1.
	if err := gate.enqueue(t.Context(), target, VideoPacket{Codec: "png", Data: []byte("png"), KeyFrame: true}); err != nil {
		t.Fatalf("enqueue(png) error = %v", err)
	}
	got := <-ch
	if got.Codec != "png" {
		t.Fatalf("got codec %q, want png", got.Codec)
	}

	// Dependent H.264 P-frame must now be dropped because k1 was evicted.
	if err := gate.enqueue(t.Context(), target, VideoPacket{Codec: "h264", Data: []byte("p2"), KeyFrame: false}); err != nil {
		t.Fatalf("enqueue(p2) error = %v", err)
	}
	if len(ch) != 0 {
		t.Fatal("dependent p2 leaked through after PNG evicted k1")
	}
}

func TestQUICSessionPNGAnchorEnablesSubsequentTilesAndGapBlocksTiles(t *testing.T) {
	s := &QUICSession{
		videoIn:    make(chan VideoPacket, 8),
		videoDrops: make(chan struct{}, 1),
		done:       make(chan struct{}),
	}

	// Gap before PNG (seq 2 missing): PNG still anchors subsequent tile seq=4, while H.264 P-frame stays blocked.
	s.deliverInboundVideo(1, VideoPacket{Codec: "h264", Data: []byte("k1"), KeyFrame: true})
	<-s.videoIn
	s.deliverInboundVideo(3, VideoPacket{Codec: "png", Data: []byte("png3"), KeyFrame: true})
	if got := <-s.videoIn; string(got.Data) != "png3" {
		t.Fatalf("expected png3, got %q", string(got.Data))
	}
	<-s.videoDrops

	s.deliverInboundVideo(4, VideoPacket{Codec: "tile", Data: []byte("tile4"), KeyFrame: false})
	if len(s.videoIn) != 1 {
		t.Fatal("tile4 following png3 anchor should have been delivered")
	}
	if got := <-s.videoIn; string(got.Data) != "tile4" {
		t.Fatalf("expected tile4, got %q", string(got.Data))
	}

	// Gap in tile stream (seq 5 missing): tile seq=6 must be dropped and trigger videoDrops.
	s.deliverInboundVideo(6, VideoPacket{Codec: "tile", Data: []byte("tile6"), KeyFrame: false})
	if len(s.videoIn) != 0 {
		t.Fatal("tile6 with missing tile5 should have been dropped")
	}
	select {
	case <-s.videoDrops:
	default:
		t.Fatal("expected videoDrops notification for missing tile5")
	}

	// Next tile seq=7 remains blocked until a new PNG anchor arrives.
	s.deliverInboundVideo(7, VideoPacket{Codec: "tile", Data: []byte("tile7"), KeyFrame: false})
	if len(s.videoIn) != 0 {
		t.Fatal("tile7 should remain blocked until fresh PNG anchor")
	}

	// Fresh PNG seq=8 re-anchors tile stream so tile seq=9 delivers cleanly.
	s.deliverInboundVideo(8, VideoPacket{Codec: "png", Data: []byte("png8"), KeyFrame: true})
	if got := <-s.videoIn; string(got.Data) != "png8" {
		t.Fatalf("expected png8, got %q", string(got.Data))
	}
	s.deliverInboundVideo(9, VideoPacket{Codec: "tile", Data: []byte("tile9"), KeyFrame: false})
	if len(s.videoIn) != 1 {
		t.Fatal("tile9 after fresh png8 anchor should have been delivered")
	}
	if got := <-s.videoIn; string(got.Data) != "tile9" {
		t.Fatalf("expected tile9, got %q", string(got.Data))
	}
}
