package attach

import (
	"bytes"
	"context"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/protocol"
	"github.com/lw396/termcast-browser/internal/term"
	"github.com/lw396/termcast-browser/internal/transport"
)

func TestNetworkFeedbackTrackerImmediateFirstEchoAndQueueDelayDelta(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tracker := newNetworkFeedbackTracker(true, func() time.Time { return now })

	// First packet must immediately wake emitter for cold-start RTT.
	tracker.recordPacket(transport.VideoPacket{
		Codec:     "h264",
		Data:      make([]byte, 4000),
		Timestamp: 10 * time.Millisecond,
	}, 0)
	select {
	case <-tracker.wake():
	default:
		t.Fatal("expected immediate wake on first packet")
	}

	now = now.Add(2 * time.Millisecond)
	first, ok := tracker.snapshotAndReset()
	if !ok {
		t.Fatal("snapshotAndReset(first) = false, want true")
	}
	if first.EchoTimestampNs != int64(10*time.Millisecond) {
		t.Fatalf("EchoTimestampNs = %d, want %d", first.EchoTimestampNs, int64(10*time.Millisecond))
	}
	if first.HoldTimeMs != 2.0 {
		t.Fatalf("HoldTimeMs = %.2f, want 2.0", first.HoldTimeMs)
	}
	if first.FramesReceived != 1 || first.BytesReceived != 4000 {
		t.Fatalf("first frames/bytes = (%d, %d), want (1, 4000)", first.FramesReceived, first.BytesReceived)
	}

	// Next 3 packets spaced 33ms on sender, arriving 45ms apart on viewer (+12ms queueing delta each).
	sendTS := 10 * time.Millisecond
	for i := range 3 {
		now = now.Add(45 * time.Millisecond)
		sendTS += 33 * time.Millisecond
		tracker.recordPacket(transport.VideoPacket{
			Codec:     "h264",
			Data:      make([]byte, 5000),
			Timestamp: sendTS,
		}, i+1)
	}
	tracker.recordDrop()
	now = now.Add(5 * time.Millisecond)

	second, ok := tracker.snapshotAndReset()
	if !ok {
		t.Fatal("snapshotAndReset(second) = false, want true")
	}
	if second.FramesReceived != 3 || second.BytesReceived != 15000 || second.FramesDropped != 1 {
		t.Fatalf("second counts = %+v, want frames=3 bytes=15000 dropped=1", second)
	}
	if second.RenderBacklog != 3 {
		t.Fatalf("RenderBacklog = %d, want 3", second.RenderBacklog)
	}
	if second.SendDeltaMs < 98 || second.SendDeltaMs > 100 {
		t.Fatalf("SendDeltaMs = %.2f, want ~99ms", second.SendDeltaMs)
	}
	if second.RecvDeltaMs < 134 || second.RecvDeltaMs > 138 {
		t.Fatalf("RecvDeltaMs = %.2f, want ~137ms", second.RecvDeltaMs)
	}
	if second.RecvDeltaMs-second.SendDeltaMs < 30 {
		t.Fatalf("expected positive queueing delta, got recv=%.2f send=%.2f", second.RecvDeltaMs, second.SendDeltaMs)
	}

	// Idle gap > 500ms must not pollute SendDeltaMs/RecvDeltaMs.
	now = now.Add(2 * time.Second)
	sendTS += 2 * time.Second
	tracker.recordPacket(transport.VideoPacket{
		Codec:     "h264",
		Data:      make([]byte, 2000),
		Timestamp: sendTS,
	}, 0)
	afterIdle, ok := tracker.snapshotAndReset()
	if !ok {
		t.Fatal("snapshotAndReset(afterIdle) = false, want true")
	}
	if afterIdle.SendDeltaMs != 0 || afterIdle.RecvDeltaMs != 0 {
		t.Fatalf("idle gap polluted deltas: send=%.2f recv=%.2f", afterIdle.SendDeltaMs, afterIdle.RecvDeltaMs)
	}
}

func TestNetworkFeedbackTrackerResetClearsStateAndReArmsImmediateEcho(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tracker := newNetworkFeedbackTracker(true, func() time.Time { return now })

	tracker.recordPacket(transport.VideoPacket{
		Codec:     "h264",
		Data:      make([]byte, 1000),
		Timestamp: 50 * time.Millisecond,
	}, 0)
	_, _ = tracker.snapshotAndReset()
	select {
	case <-tracker.wake():
	default:
	}

	// Reset as on SSH->QUIC upgrade.
	tracker.reset(true)
	now = now.Add(20 * time.Millisecond)
	tracker.recordPacket(transport.VideoPacket{
		Codec:     "h264",
		Data:      make([]byte, 2000),
		Timestamp: 100 * time.Millisecond,
	}, 0)
	select {
	case <-tracker.wake():
	default:
		t.Fatal("expected immediate wake after reset")
	}
	fb, ok := tracker.snapshotAndReset()
	if !ok {
		t.Fatal("snapshotAndReset() = false after reset")
	}
	if fb.SendDeltaMs != 0 || fb.RecvDeltaMs != 0 {
		t.Fatalf("reset leaked prior deltas: send=%.2f recv=%.2f", fb.SendDeltaMs, fb.RecvDeltaMs)
	}
	if fb.EchoTimestampNs != int64(100*time.Millisecond) {
		t.Fatalf("EchoTimestampNs = %d, want %d", fb.EchoTimestampNs, int64(100*time.Millisecond))
	}
}

type blockingControlVideoSession struct {
	videoCh        chan transport.VideoPacket
	controlStarted chan struct{}
	once           sync.Once
}

func (s *blockingControlVideoSession) SendVideo(context.Context, transport.VideoPacket) error {
	return nil
}

func (s *blockingControlVideoSession) RecvVideo(ctx context.Context) (transport.VideoPacket, error) {
	select {
	case pkt, ok := <-s.videoCh:
		if !ok {
			return transport.VideoPacket{}, io.EOF
		}
		return pkt, nil
	case <-ctx.Done():
		return transport.VideoPacket{}, ctx.Err()
	}
}

func (s *blockingControlVideoSession) SendControl(ctx context.Context, _ protocol.ControlMessage) error {
	s.once.Do(func() { close(s.controlStarted) })
	<-ctx.Done()
	return ctx.Err()
}

func (s *blockingControlVideoSession) RecvControl(ctx context.Context) (protocol.ControlMessage, error) {
	<-ctx.Done()
	return protocol.ControlMessage{}, ctx.Err()
}

func (s *blockingControlVideoSession) Close() error { return nil }

func TestNetworkFeedbackNeverStallsVideoDecodingOrRendering(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	sess := &blockingControlVideoSession{
		videoCh:        make(chan transport.VideoPacket, 8),
		controlStarted: make(chan struct{}),
	}
	rawEnc := media.NewRawEncoder()
	rawDec := media.NewRawDecoder()
	defer rawDec.Close()

	var renderOut bytes.Buffer
	renderer := term.NewRenderer(&renderOut)
	renderer.SetMode(term.GraphicsModeInline)

	rt := &viewerRuntime{
		sess:            sess,
		dec:             rawDec,
		renderer:        renderer,
		topBar:          term.NewTopBar(&renderOut),
		parser:          term.NewInputParser(),
		metrics:         newViewerPipelineMetrics(nil),
		networkFeedback: newNetworkFeedbackTracker(true, nil),
	}

	loopCtx, stopLoop := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { rt.networkFeedback.runLoop(loopCtx, sess, 20*time.Millisecond) })

	videoDone := make(chan error, 1)
	go func() { videoDone <- rt.renderVideoStream(loopCtx) }()

	// Feed 5 frames while SendControl is blocked; all 5 must decode & render promptly.
	rgba := bytes.Repeat([]byte{0x10, 0x20, 0x30, 0xff}, 4*4)
	for i := range 5 {
		pkt, err := rawEnc.Encode(&media.Frame{
			Width: 4, Height: 4, Stride: 16, Format: media.PixelFormatRGBA,
			Data: rgba, Timestamp: time.Duration(i+1) * 20 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("Encode() error = %v", err)
		}
		sess.videoCh <- transport.VideoPacket{
			Codec: string(pkt.Codec), Data: pkt.Data, Timestamp: pkt.Timestamp, KeyFrame: pkt.KeyFrame,
		}
	}
	close(sess.videoCh)

	select {
	case <-videoDone:
	case <-time.After(1 * time.Second):
		t.Fatal("renderVideoStream stalled while SendControl was blocked")
	}

	if snap := rt.metrics.snapshot(); snap.FramesDecoded != 5 {
		t.Fatalf("FramesDecoded = %d, want 5", snap.FramesDecoded)
	}
	select {
	case <-sess.controlStarted:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("feedback loop never attempted to send network_feedback")
	}

	stopLoop()
	wg.Wait()
}

func TestClientHandshakeNegotiatesNetworkFeedbackForRemoteOnly(t *testing.T) {
	cases := []struct {
		name      string
		host      string
		codec     media.Codec
		wantOffer bool
	}{
		{name: "remote_h264", host: "devbox", codec: media.CodecH264, wantOffer: true},
		{name: "local_raw", host: "", codec: media.CodecRaw, wantOffer: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clientConn, serverConn := net.Pipe()
			defer clientConn.Close()
			defer serverConn.Close()

			var gotClient protocol.ClientHello
			srvDone := make(chan error, 1)
			go func() {
				_, err := transport.ServerHandshake(t.Context(), serverConn, func(ch protocol.ClientHello) protocol.ServerHello {
					gotClient = ch
					return protocol.ServerHello{
						Version:         protocol.Version,
						Codec:           string(tc.codec),
						NetworkFeedback: ch.NetworkFeedback && tc.codec.IsInterFrame(),
					}
				})
				srvDone <- err
			}()

			c := NewClient(Config{Host: tc.host, Codec: tc.codec})
			hello, err := c.performHandshake(t.Context(), clientConn, protocol.Viewport{Width: 800, Height: 600})
			if err != nil {
				t.Fatalf("performHandshake() error = %v", err)
			}
			if err := <-srvDone; err != nil {
				t.Fatalf("ServerHandshake() error = %v", err)
			}
			if gotClient.NetworkFeedback != tc.wantOffer {
				t.Fatalf("ClientHello.NetworkFeedback = %v, want %v", gotClient.NetworkFeedback, tc.wantOffer)
			}
			if hello.NetworkFeedback != tc.wantOffer {
				t.Fatalf("ServerHello.NetworkFeedback = %v, want %v", hello.NetworkFeedback, tc.wantOffer)
			}
		})
	}
}

func TestViewerRuntimeMapsNetworkDiagnosticsIntoSettingsModal(t *testing.T) {
	var out bytes.Buffer
	renderer := term.NewRenderer(&out)
	renderer.SetMode(term.GraphicsModeSHM)

	modal := term.NewSettingsModal(&out)
	modal.SetWinSize(term.WinSize{Cols: 80, Rows: 24})

	rt := &viewerRuntime{
		renderer: renderer,
		topBar:   term.NewTopBar(&out),
		parser:   term.NewInputParser(),
		metrics:  newViewerPipelineMetrics(nil),
		winSize:  term.WinSize{Cols: 80, Rows: 24},
		settings: settingsState{
			modal:           modal,
			baseTransport:   transportModeSSH,
			transportMode:   transportModeQUIC,
			targetHost:      "devbox",
			negotiatedCodec: "h264",
			open:            true,
		},
	}

	rt.applySessionStatus(protocol.SessionStatus{
		Codec:        "h264",
		Encoder:      "libx264",
		Chroma:       "4:4:4",
		BitrateKbps:  12000,
		LinkState:    "fast",
		AdaptiveTier: "ultra",
		Pipeline: &protocol.PipelineMetrics{
			FramesSent:    20,
			EstimatedKbps: 14500,
			RTTMs:         3.5,
			MinRTTMs:      2.0,
		},
	})

	rendered := out.String()
	for _, want := range []string{"fast", "rtt 3.5ms (min 2.0ms)", "14.5 Mbps", "12000 kbps (ultra)"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("settings modal output missing %q:\n%s", want, rendered)
		}
	}
}

func TestNetworkFeedbackUsesWireArrivalTimeWhenViewerRenderIsSlow(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	clientConn, serverConn := net.Pipe()
	clientSess := transport.NewStreamSession(clientConn)
	serverSess := transport.NewStreamSession(serverConn)
	defer func() {
		_ = clientSess.Close()
		_ = serverSess.Close()
	}()

	start := time.Now().Add(-time.Millisecond)
	tracker := newNetworkFeedbackTracker(true, time.Now)

	// Host bursts 5 frames every 15ms over a 0ms local LAN pipe.
	go func() {
		for i := range 5 {
			ts := time.Since(start)
			_ = serverSess.SendVideo(ctx, transport.VideoPacket{
				Codec:     "h264",
				Data:      make([]byte, 8192),
				Timestamp: ts,
				KeyFrame:  i == 0,
			})
			time.Sleep(15 * time.Millisecond)
		}
	}()

	// Viewer pops frame 0 immediately, then takes 90ms to decode+render (simulating 3552x1762 on macOS),
	// so frames 1..4 sit in StreamSession.videoIn for ~75-90ms before RecvVideo pops them.
	for i := range 5 {
		pkt, err := clientSess.RecvVideo(ctx)
		if err != nil {
			t.Fatalf("RecvVideo(%d) error = %v", i, err)
		}
		if i == 0 {
			tracker.recordPacket(pkt, clientSess.PendingVideoFrames())
			_, _ = tracker.snapshotAndReset()
			time.Sleep(90 * time.Millisecond)
			continue
		}
		tracker.recordPacket(pkt, clientSess.PendingVideoFrames())
	}

	fb, ok := tracker.snapshotAndReset()
	if !ok {
		t.Fatal("expected feedback snapshot after slow-viewer burst")
	}
	// Host computes RTT = (now - start) - EchoTimestampNs - HoldTimeMs.
	// True wire RTT on net.Pipe is < 5ms; if recordPacket ignored wire arrival time,
	// measured RTT would be inflated by ~40-80ms of videoIn wait!
	hostRTT := time.Since(start) - time.Duration(fb.EchoTimestampNs) - time.Duration(fb.HoldTimeMs*float64(time.Millisecond))
	if hostRTT > 25*time.Millisecond {
		t.Fatalf("host RTT poisoned by slow viewer videoIn wait: got %v (hold=%.1fms), want <= 25ms", hostRTT, fb.HoldTimeMs)
	}
}
