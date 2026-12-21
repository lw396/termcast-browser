package transport_test

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/transport"
)

func TestSessionRawFramesOverwriteOldestWithoutInterFrameGating(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	c1, c2 := net.Pipe()
	sender := transport.NewStreamSession(c1)
	receiver := transport.NewStreamSession(c2)
	t.Cleanup(func() {
		_ = sender.Close()
		_ = receiver.Close()
	})

	// Send more raw frames than the queue holds while receiver is not reading;
	// raw frames must stay deliverable without waiting for a keyframe flag.
	for i := range 24 {
		pkt := transport.VideoPacket{
			Codec:    "raw",
			Data:     []byte{byte(i)},
			KeyFrame: false,
		}
		if err := sender.SendVideo(ctx, pkt); err != nil {
			t.Fatalf("SendVideo(raw %d) error = %v", i, err)
		}
	}

	got, err := receiver.RecvVideo(ctx)
	if err != nil {
		t.Fatalf("RecvVideo() error = %v", err)
	}
	if got.Codec != "raw" || len(got.Data) != 1 {
		t.Fatalf("RecvVideo() = %+v, want raw packet", got)
	}
}

func TestSessionPNGPacketPreservesInterFrameGOPGate(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	c1, c2 := net.Pipe()
	sender := transport.NewStreamSession(c1)
	receiver := transport.NewStreamSession(c2)
	t.Cleanup(func() {
		_ = sender.Close()
		_ = receiver.Close()
	})

	// Overflow the H.264 send queue while the receiver is paused so sendGate enters awaitingKeyFrame.
	if err := sender.SendVideo(ctx, transport.VideoPacket{Codec: "h264", Data: []byte("k0"), KeyFrame: true}); err != nil {
		t.Fatalf("SendVideo(k0) error = %v", err)
	}
	for i := range 24 {
		if err := sender.SendVideo(ctx, transport.VideoPacket{Codec: "h264", Data: []byte{byte(i)}, KeyFrame: false}); err != nil {
			t.Fatalf("SendVideo(p%d) error = %v", i, err)
		}
	}

	// Send a lossless PNG frame while H.264 GOP is broken, followed by a broken H.264 P-frame and a fresh H.264 keyframe.
	if err := sender.SendVideo(ctx, transport.VideoPacket{Codec: "png", Data: []byte("png-settle"), KeyFrame: true}); err != nil {
		t.Fatalf("SendVideo(png) error = %v", err)
	}
	if err := sender.SendVideo(ctx, transport.VideoPacket{Codec: "h264", Data: []byte("stale-p"), KeyFrame: false}); err != nil {
		t.Fatalf("SendVideo(stale-p) error = %v", err)
	}

	// Drain until we see the PNG packet, then send a fresh H.264 keyframe and confirm stale-p never arrived.
	sawPNG := false
	for !sawPNG {
		pkt, err := receiver.RecvVideo(ctx)
		if err != nil {
			t.Fatalf("RecvVideo() error = %v", err)
		}
		if pkt.Codec == "h264" && string(pkt.Data) == "stale-p" {
			t.Fatal("broken H.264 P-frame leaked through after PNG packet")
		}
		if pkt.Codec == "png" && string(pkt.Data) == "png-settle" {
			sawPNG = true
		}
	}

	if err := sender.SendVideo(ctx, transport.VideoPacket{Codec: "h264", Data: []byte("k1"), KeyFrame: true}); err != nil {
		t.Fatalf("SendVideo(k1) error = %v", err)
	}
	got, err := receiver.RecvVideo(ctx)
	if err != nil {
		t.Fatalf("RecvVideo(k1) error = %v", err)
	}
	if got.Codec != "h264" || !got.KeyFrame || string(got.Data) != "k1" {
		t.Fatalf("after PNG expected fresh H.264 keyframe k1, got codec=%q key=%v data=%q", got.Codec, got.KeyFrame, string(got.Data))
	}
}

func TestStreamSessionKeyframeDrainDoesNotInflateDroppedFrames(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	c1, c2 := net.Pipe()
	sender := transport.NewStreamSession(c1)
	receiver := transport.NewStreamSession(c2)
	t.Cleanup(func() {
		_ = sender.Close()
		_ = receiver.Close()
	})

	// Receiver is not reading yet, so frames queue in sender's videoOut without overflowing.
	if err := sender.SendVideo(ctx, transport.VideoPacket{Codec: "h264", Data: []byte("k0"), KeyFrame: true}); err != nil {
		t.Fatalf("SendVideo(k0) error = %v", err)
	}
	for i := range 3 {
		if err := sender.SendVideo(ctx, transport.VideoPacket{Codec: "h264", Data: []byte{byte(i + 1)}}); err != nil {
			t.Fatalf("SendVideo(p%d) error = %v", i+1, err)
		}
	}

	// Sending a fresh keyframe supersedes queued stale frames without counting as a congestion drop.
	if err := sender.SendVideo(ctx, transport.VideoPacket{Codec: "h264", Data: []byte("k1"), KeyFrame: true}); err != nil {
		t.Fatalf("SendVideo(k1) error = %v", err)
	}
	if got := sender.VideoSendStats().DroppedFrames; got != 0 {
		t.Fatalf("DroppedFrames after keyframe drain = %d, want 0", got)
	}

	// Overflowing the send queue with P-frames MUST still increment DroppedFrames.
	for i := range 24 {
		if err := sender.SendVideo(ctx, transport.VideoPacket{Codec: "h264", Data: []byte{byte(i + 10)}}); err != nil {
			t.Fatalf("SendVideo(overflow %d) error = %v", i, err)
		}
	}
	if got := sender.VideoSendStats().DroppedFrames; got == 0 {
		t.Fatal("DroppedFrames after queue overflow = 0, want > 0")
	}
}

func TestSessionPNGAnchorUnblocksTileDeltasAfterDropWhilePreservingVideoGate(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	c1, c2 := net.Pipe()
	sender := transport.NewStreamSession(c1)
	receiver := transport.NewStreamSession(c2)
	t.Cleanup(func() {
		_ = sender.Close()
		_ = receiver.Close()
	})

	// Overflow send queue with H.264 frames so both video and tile gates are broken after drops.
	if err := sender.SendVideo(ctx, transport.VideoPacket{Codec: "h264", Data: []byte("k0"), KeyFrame: true}); err != nil {
		t.Fatalf("SendVideo(k0) error = %v", err)
	}
	for i := range 24 {
		if err := sender.SendVideo(ctx, transport.VideoPacket{Codec: "tile", Data: []byte{byte(i)}, KeyFrame: false}); err != nil {
			t.Fatalf("SendVideo(tile %d) error = %v", i, err)
		}
	}

	// Send PNG anchor followed by a tile delta and a stale H.264 P-frame.
	if err := sender.SendVideo(ctx, transport.VideoPacket{Codec: "png", Data: []byte("png-anchor"), KeyFrame: true}); err != nil {
		t.Fatalf("SendVideo(png-anchor) error = %v", err)
	}
	if err := sender.SendVideo(ctx, transport.VideoPacket{Codec: "tile", Data: []byte("tile-after-png"), KeyFrame: false}); err != nil {
		t.Fatalf("SendVideo(tile-after-png) error = %v", err)
	}
	if err := sender.SendVideo(ctx, transport.VideoPacket{Codec: "h264", Data: []byte("stale-p"), KeyFrame: false}); err != nil {
		t.Fatalf("SendVideo(stale-p) error = %v", err)
	}

	sawPNG := false
	sawTile := false
	for !sawTile {
		pkt, err := receiver.RecvVideo(ctx)
		if err != nil {
			t.Fatalf("RecvVideo() error = %v", err)
		}
		if pkt.Codec == "h264" && string(pkt.Data) == "stale-p" {
			t.Fatal("stale H.264 P-frame leaked through after PNG anchor")
		}
		if pkt.Codec == "png" && string(pkt.Data) == "png-anchor" {
			sawPNG = true
		}
		if pkt.Codec == "tile" && string(pkt.Data) == "tile-after-png" {
			if !sawPNG {
				t.Fatal("tile packet arrived before its PNG anchor")
			}
			sawTile = true
		}
	}
}
