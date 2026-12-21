//go:build linux

package e2e

import (
	"context"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/lw396/termcast-browser/internal/media"
	"github.com/lw396/termcast-browser/internal/transport"
)

func TestE2ETileDiffLocalizedUpdatesAndFullScreenTransitionsOverPTY(t *testing.T) {
	if _, err := media.DiscoverFFmpeg(); err != nil {
		t.Skipf("real ffmpeg unavailable: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
	defer cancel()

	site := startTileDiffTestSite(t)
	h := NewHarness(t, testBinaryPath)
	h.StartServeReady(t, ctx, "--quic-addr", "off", "--codec", "h264", "--initial-url", site.URL)
	daemonPID := h.DaemonPID()
	if daemonPID <= 0 {
		t.Fatal("DaemonPID() = 0 after StartServeReady")
	}

	viewer, err := h.StartAttach(ctx, pty.Winsize{Cols: 80, Rows: 24, X: 640, Y: 480}, "--codec", "h264")
	if err != nil {
		t.Fatalf("StartAttach() error = %v", err)
	}
	defer viewer.Close()

	waitForRawMode(t, viewer)
	vt := NewVirtualKittyTerminal(viewer, VirtualKittyConfig{SupportSHM: true, SupportFile: true})

	// 1. Initial settled lossless anchor renders exact slate bg, red box, and 1px stripes.
	waitForSHMFrameMatching(t, vt, losslessSHMExpect{
		label: "initial slate bg + red box + 1px stripes",
		match: func(f CapturedKittyFrame) bool {
			return matchesTileDiffExactSHM(f, tileBGSlate, tileBoxRed)
		},
	})

	// 2. Localized DOM update ('a' -> green box) preserves exact unchanged pixels and renders green box.
	if _, err := viewer.Write([]byte("a")); err != nil {
		t.Fatalf("Write('a') error = %v", err)
	}
	waitForSHMFrameMatching(t, vt, losslessSHMExpect{
		label: "localized green box + intact slate bg & 1px stripes",
		match: func(f CapturedKittyFrame) bool {
			return matchesTileDiffExactSHM(f, tileBGSlate, tileBoxGrn)
		},
	})

	// 3. Full-viewport transition ('f' -> blue bg) switches cleanly to video and settles to exact blue bg.
	if _, err := viewer.Write([]byte("f")); err != nil {
		t.Fatalf("Write('f') error = %v", err)
	}
	waitForSHMFrameMatching(t, vt, losslessSHMExpect{
		label: "full-viewport blue bg + green box + 1px stripes",
		match: func(f CapturedKittyFrame) bool {
			return matchesTileDiffExactSHM(f, tileBGBlue, tileBoxGrn)
		},
	})

	// 4. Localized update ('b' -> orange box) after re-anchoring renders accurately on blue bg.
	if _, err := viewer.Write([]byte("b")); err != nil {
		t.Fatalf("Write('b') error = %v", err)
	}
	waitForSHMFrameMatching(t, vt, losslessSHMExpect{
		label: "localized orange box + intact blue bg & 1px stripes",
		match: func(f CapturedKittyFrame) bool {
			return matchesTileDiffExactSHM(f, tileBGBlue, tileBoxOrg)
		},
	})

	// 5. Full-viewport transition back to slate ('f') produces no corruption or hangs.
	if _, err := viewer.Write([]byte("f")); err != nil {
		t.Fatalf("Write(second 'f') error = %v", err)
	}
	waitForSHMFrameMatching(t, vt, losslessSHMExpect{
		label: "full-viewport return to slate bg + orange box",
		match: func(f CapturedKittyFrame) bool {
			return matchesTileDiffExactSHM(f, tileBGSlate, tileBoxOrg)
		},
	})

	// 6. Clean detach via Ctrl+\ restores termios and keeps Host Daemon alive.
	viewerPID := viewer.PID()
	if _, err := viewer.Write([]byte("\x1b[92;5u")); err != nil {
		t.Fatalf("Write(Ctrl+\\) error = %v", err)
	}
	waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
	defer waitCancel()
	if err := viewer.Wait(waitCtx); err != nil {
		t.Fatalf("viewer.Wait() error = %v", err)
	}
	restored, err := ReadPTYTermios(viewer)
	if err != nil {
		t.Fatalf("ReadPTYTermios() error = %v", err)
	}
	if !restored.IsCanonicalEcho() {
		t.Fatalf("PTY termios not restored after exit: %+v", restored)
	}
	if leaked, err := HasLeakedSHMForPID(viewerPID); err != nil || len(leaked) > 0 {
		t.Fatalf("HasLeakedSHMForPID(%d) = (%v, %v), want none", viewerPID, leaked, err)
	}
	if h.DaemonPID() != daemonPID {
		t.Fatalf("Host Daemon PID changed or died: got %d, want %d", h.DaemonPID(), daemonPID)
	}
}

func TestE2ETileDiffWireModeSwitchingAndLegacyCompat(t *testing.T) {
	realFFmpeg, err := media.DiscoverFFmpeg()
	if err != nil {
		t.Skipf("real ffmpeg unavailable: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()

	site := startTileDiffTestSite(t)
	h := NewHarness(t, testBinaryPath)
	h.StartServeReady(t, ctx, "--quic-addr", "off", "--codec", "h264", "--initial-url", site.URL)

	// 1. TileDiff-capable peer negotiates TileDiff=true and receives png -> tile -> h264 keyframe -> png -> tile.
	wire := dialE2ETileDiffSession(t, ctx, h.SocketPath, true)
	if !wire.hello.IdleLossless || !wire.hello.TileDiff {
		t.Fatalf("ServerHello = %+v, want IdleLossless=true TileDiff=true", wire.hello)
	}
	primaryDec, err := media.NewFFmpegDecoder(media.DecoderConfig{Codec: media.CodecH264, FFmpegBin: realFFmpeg})
	if err != nil {
		t.Fatalf("NewFFmpegDecoder() error = %v", err)
	}
	dec := media.NewMixedDecoderWithTileDiff(primaryDec)
	defer dec.Close()

	wire.waitForDecodedPacket(t, ctx, wirePacketExpect{
		label: "initial lossless PNG anchor",
		dec:   dec,
		match: func(pkt transport.VideoPacket, f *media.Frame) bool {
			return pkt.Codec == string(media.CodecPNG) &&
				sampleMediaFrame(f, 28, 28) == tileBoxRed &&
				sampleMediaFrame(f, 220, 220) == tileBGSlate
		},
	})

	// Localized update ('a') must emit a CodecTile packet bypassing video encoder.
	sendE2ECharKey(t, ctx, wire.sess, "a")
	wire.waitForDecodedPacket(t, ctx, wirePacketExpect{
		label: "localized CodecTile green box packet",
		dec:   dec,
		match: func(pkt transport.VideoPacket, f *media.Frame) bool {
			return pkt.Codec == string(media.CodecTile) &&
				colorNear(sampleMediaFrame(f, 28, 28), tileBoxGrn, 16) &&
				sampleMediaFrame(f, 220, 220) == tileBGSlate
		},
	})

	// Full-viewport transition ('f') must switch back to video with a clean H.264 keyframe.
	sendE2ECharKey(t, ctx, wire.sess, "f")
	wire.waitForDecodedPacket(t, ctx, wirePacketExpect{
		label: "full-viewport H.264 keyframe switch",
		dec:   dec,
		match: func(pkt transport.VideoPacket, f *media.Frame) bool {
			return pkt.Codec == string(media.CodecH264) && pkt.KeyFrame &&
				colorNear(sampleMediaFrame(f, 220, 220), tileBGBlue, 24)
		},
	})

	// Subsequent idle period re-establishes PNG anchor cleanly.
	wire.waitForDecodedPacket(t, ctx, wirePacketExpect{
		label: "post-motion PNG re-anchor on blue bg",
		dec:   dec,
		match: func(pkt transport.VideoPacket, f *media.Frame) bool {
			return pkt.Codec == string(media.CodecPNG) &&
				sampleMediaFrame(f, 220, 220) == tileBGBlue
		},
	})

	// Localized update ('b') after re-anchor transmits as CodecTile again.
	sendE2ECharKey(t, ctx, wire.sess, "b")
	wire.waitForDecodedPacket(t, ctx, wirePacketExpect{
		label: "post-reanchor CodecTile orange box packet",
		dec:   dec,
		match: func(pkt transport.VideoPacket, f *media.Frame) bool {
			return pkt.Codec == string(media.CodecTile) &&
				colorNear(sampleMediaFrame(f, 28, 28), tileBoxOrg, 16) &&
				sampleMediaFrame(f, 220, 220) == tileBGBlue
		},
	})
	_ = wire.sess.Close()

	// 2. Legacy peer without TileDiff negotiates TileDiff=false and receives zero CodecTile packets.
	legacy := dialE2ETileDiffSession(t, ctx, h.SocketPath, false)
	if legacy.hello.TileDiff {
		t.Fatalf("legacy ServerHello.TileDiff = true, want false")
	}
	legacyPrimary, err := media.NewFFmpegDecoder(media.DecoderConfig{Codec: media.CodecH264, FFmpegBin: realFFmpeg})
	if err != nil {
		t.Fatalf("NewFFmpegDecoder(legacy) error = %v", err)
	}
	legacyDec := media.NewMixedDecoder(legacyPrimary)
	defer legacyDec.Close()

	legacy.waitForDecodedPacket(t, ctx, wirePacketExpect{
		label: "legacy initial PNG anchor",
		dec:   legacyDec,
		match: func(pkt transport.VideoPacket, f *media.Frame) bool {
			if pkt.Codec == string(media.CodecTile) {
				t.Fatalf("unexpected CodecTile packet sent to legacy peer")
			}
			return pkt.Codec == string(media.CodecPNG)
		},
	})
	sendE2ECharKey(t, ctx, legacy.sess, "a")
	legacy.waitForDecodedPacket(t, ctx, wirePacketExpect{
		label: "legacy localized update without CodecTile",
		dec:   legacyDec,
		match: func(pkt transport.VideoPacket, f *media.Frame) bool {
			if pkt.Codec == string(media.CodecTile) {
				t.Fatalf("unexpected CodecTile packet sent to legacy peer on localized update")
			}
			return colorNear(sampleMediaFrame(f, 28, 28), tileBoxGrn, 24)
		},
	})
}
