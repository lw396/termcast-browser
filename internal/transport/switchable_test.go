package transport

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/protocol"
)

func TestSwitchableSessionProxiesInitialAndUpgradesAtomically(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	s1A, s1B := newPipeSessionPair(t)
	s2A, s2B := newPipeSessionPair(t)

	sw := NewSwitchableSession(s1A)
	defer sw.Close()

	// Initial traffic flows over s1.
	wantCtrl1 := protocol.ControlMessage{
		Type:   protocol.MessageTypeResize,
		Resize: &protocol.ResizeEvent{Width: 800, Height: 600},
	}
	if err := sw.SendControl(ctx, wantCtrl1); err != nil {
		t.Fatalf("SendControl(initial) error = %v", err)
	}
	gotCtrl1, err := s1B.RecvControl(ctx)
	if err != nil || gotCtrl1.Resize == nil || gotCtrl1.Resize.Width != 800 {
		t.Fatalf("s1B.RecvControl() = (%+v, %v), want width=800", gotCtrl1, err)
	}

	// Start a blocked RecvControl before upgrade; it must survive upgrade and receive from s2.
	recvCh := make(chan protocol.ControlMessage, 1)
	recvErrCh := make(chan error, 1)
	go func() {
		msg, err := sw.RecvControl(ctx)
		if err != nil {
			recvErrCh <- err
			return
		}
		recvCh <- msg
	}()

	if err := sw.Upgrade(s2A); err != nil {
		t.Fatalf("Upgrade() error = %v", err)
	}

	// Old peer s1B must observe graceful close.
	if _, err := s1B.RecvControl(ctx); err == nil {
		t.Fatal("s1B.RecvControl() succeeded after upgrade, want close error")
	}

	// New peer s2B sends control + video, and receives control from sw.
	wantCtrl2 := protocol.ControlMessage{
		Type:           protocol.MessageTypeWorkspaceState,
		WorkspaceState: &protocol.WorkspaceState{FocusedPageID: "after-upgrade"},
	}
	if err := s2B.SendControl(ctx, wantCtrl2); err != nil {
		t.Fatalf("s2B.SendControl() error = %v", err)
	}
	select {
	case err := <-recvErrCh:
		t.Fatalf("blocked RecvControl failed across upgrade: %v", err)
	case got := <-recvCh:
		if got.WorkspaceState == nil || got.WorkspaceState.FocusedPageID != "after-upgrade" {
			t.Fatalf("got control = %+v, want after-upgrade", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for control message after upgrade")
	}

	if err := s2B.SendVideo(ctx, VideoPacket{Codec: "h264", Data: []byte("keyframe"), KeyFrame: true}); err != nil {
		t.Fatalf("s2B.SendVideo() error = %v", err)
	}
	pkt, err := sw.RecvVideo(ctx)
	if err != nil || string(pkt.Data) != "keyframe" || !pkt.KeyFrame {
		t.Fatalf("RecvVideo() = (%+v, %v), want keyframe", pkt, err)
	}
}

func TestSwitchableSessionBeginUpgradeSurvivesEarlyOldClose(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	s1A, s1B := newPipeSessionPair(t)
	s2A, s2B := newPipeSessionPair(t)

	sw := NewSwitchableSession(s1A)
	defer sw.Close()

	pending, err := sw.BeginUpgrade()
	if err != nil {
		t.Fatalf("BeginUpgrade() error = %v", err)
	}

	// Simulate peer closing old SSH pipe before Commit completes.
	_ = s1B.Close()
	time.Sleep(30 * time.Millisecond)

	if err := pending.Commit(s2A); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}

	if err := s2B.SendControl(ctx, protocol.ControlMessage{Type: protocol.MessageTypeRequestKeyFrame}); err != nil {
		t.Fatalf("s2B.SendControl() error = %v", err)
	}
	got, err := sw.RecvControl(ctx)
	if err != nil || got.Type != protocol.MessageTypeRequestKeyFrame {
		t.Fatalf("RecvControl() = (%+v, %v), want request_keyframe", got, err)
	}
}

func TestSwitchableSessionBeginUpgradeAbortPropagatesOldClose(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	s1A, s1B := newPipeSessionPair(t)
	sw := NewSwitchableSession(s1A)
	defer sw.Close()

	pending, err := sw.BeginUpgrade()
	if err != nil {
		t.Fatalf("BeginUpgrade() error = %v", err)
	}

	_ = s1B.Close()
	time.Sleep(30 * time.Millisecond)
	pending.Abort()

	if _, err := sw.RecvControl(ctx); err == nil {
		t.Fatal("RecvControl() succeeded after aborted upgrade with closed initial session, want error")
	}
}

func newPipeSessionPair(t *testing.T) (*StreamSession, *StreamSession) {
	t.Helper()
	c1, c2 := net.Pipe()
	s1 := NewStreamSession(c1)
	s2 := NewStreamSession(c2)
	t.Cleanup(func() {
		_ = s1.Close()
		_ = s2.Close()
	})
	return s1, s2
}

func TestSwitchableSessionForwardsVideoSendStats(t *testing.T) {
	s1A, _ := newPipeSessionPair(t)
	sw := NewSwitchableSession(s1A)
	defer sw.Close()

	var provider VideoSendStatsProvider = sw
	stats := provider.VideoSendStats()
	if stats.QueueCapacity != defaultVideoQueueSize {
		t.Fatalf("SwitchableSession.VideoSendStats().QueueCapacity = %d, want %d", stats.QueueCapacity, defaultVideoQueueSize)
	}
}
