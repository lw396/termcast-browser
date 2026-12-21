package transport

import (
	"context"
	"io"
	"net"
	"sync"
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

type deterministicCloseSession struct {
	recvErrCh chan error
	closedCh  chan struct{}
	stats     VideoSendStats
}

func newDeterministicCloseSession(stats VideoSendStats) *deterministicCloseSession {
	return &deterministicCloseSession{
		recvErrCh: make(chan error, 1),
		closedCh:  make(chan struct{}),
		stats:     stats,
	}
}

func (s *deterministicCloseSession) SendVideo(context.Context, VideoPacket) error { return nil }
func (s *deterministicCloseSession) RecvVideo(ctx context.Context) (VideoPacket, error) {
	select {
	case <-ctx.Done():
		return VideoPacket{}, ctx.Err()
	case <-s.closedCh:
		return VideoPacket{}, ErrSessionClosed
	}
}
func (s *deterministicCloseSession) SendControl(context.Context, protocol.ControlMessage) error {
	return nil
}
func (s *deterministicCloseSession) RecvControl(ctx context.Context) (protocol.ControlMessage, error) {
	select {
	case err := <-s.recvErrCh:
		return protocol.ControlMessage{}, err
	case <-ctx.Done():
		return protocol.ControlMessage{}, ctx.Err()
	case <-s.closedCh:
		return protocol.ControlMessage{}, ErrSessionClosed
	}
}
func (s *deterministicCloseSession) Close() error {
	select {
	case <-s.closedCh:
	default:
		close(s.closedCh)
	}
	return nil
}
func (s *deterministicCloseSession) VideoSendStats() VideoSendStats { return s.stats }

func TestSwitchableSessionBeginUpgradeSurvivesEarlyOldClose(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	s1 := newDeterministicCloseSession(VideoSendStats{})
	s2A, s2B := newPipeSessionPair(t)

	sw := NewSwitchableSession(s1)
	defer sw.Close()

	pending, err := sw.BeginUpgrade()
	if err != nil {
		t.Fatalf("BeginUpgrade() error = %v", err)
	}

	s1.recvErrCh <- io.EOF
	waitDeferredErr(t, sw)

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

	s1 := newDeterministicCloseSession(VideoSendStats{})
	sw := NewSwitchableSession(s1)
	defer sw.Close()

	pending, err := sw.BeginUpgrade()
	if err != nil {
		t.Fatalf("BeginUpgrade() error = %v", err)
	}

	s1.recvErrCh <- io.EOF
	waitDeferredErr(t, sw)
	pending.Abort()

	if _, err := sw.RecvControl(ctx); err == nil {
		t.Fatal("RecvControl() succeeded after aborted upgrade with closed initial session, want error")
	}
}

func waitDeferredErr(t *testing.T, sw *SwitchableSession) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		sw.mu.Lock()
		hasErr := sw.deferredErr != nil
		sw.mu.Unlock()
		if hasErr {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("timed out waiting for deferredErr to be recorded during upgrade")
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

func TestSwitchableSessionPreservesMonotonicDroppedFramesAcrossUpgrade(t *testing.T) {
	s1 := newDeterministicCloseSession(VideoSendStats{QueuedFrames: 2, QueueCapacity: 16, DroppedFrames: 5})
	s2 := newDeterministicCloseSession(VideoSendStats{QueuedFrames: 1, QueueCapacity: 4, DroppedFrames: 3})

	sw := NewSwitchableSession(s1)
	defer sw.Close()

	before := sw.VideoSendStats()
	if before.QueuedFrames != 2 || before.QueueCapacity != 16 || before.DroppedFrames != 5 {
		t.Fatalf("before upgrade VideoSendStats() = %+v, want {2 16 5}", before)
	}

	if err := sw.Upgrade(s2); err != nil {
		t.Fatalf("Upgrade() error = %v", err)
	}
	after := sw.VideoSendStats()
	if after.QueuedFrames != 1 || after.QueueCapacity != 4 || after.DroppedFrames != 8 {
		t.Fatalf("after upgrade VideoSendStats() = %+v, want {1 4 8} (monotonic drops)", after)
	}
}

func TestSwitchableSessionZeroDroppedControlFramesAcrossConcurrentQUICUpgrade(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// Use TCP loopback connections so both sides support half-close (CloseWrite)
	// and kernel buffering, matching real SSH -> Unix socket -> Daemon behavior.
	sshClientConn, sshServerConn := newTCPConnPair(t)
	clientSW := NewSwitchableSession(NewStreamSession(sshClientConn))
	defer clientSW.Close()
	serverSW := NewSwitchableSession(NewStreamSession(sshServerConn))
	defer serverSW.Close()

	cert, err := GenerateQUICCertificate()
	if err != nil {
		t.Fatalf("GenerateQUICCertificate() error = %v", err)
	}
	listener, quicAddr := listenTestQUIC(t, cert)

	const totalMessages = 200
	clientGot := make(chan int, totalMessages)
	serverGot := make(chan int, totalMessages)
	recvErr := make(chan error, 2)

	var recvWG sync.WaitGroup
	recvWG.Go(func() {
		for range totalMessages {
			msg, err := serverSW.RecvControl(ctx)
			if err != nil {
				recvErr <- err
				return
			}
			if msg.Resize == nil {
				recvErr <- context.Canceled
				return
			}
			serverGot <- msg.Resize.Width
		}
	})
	recvWG.Go(func() {
		for range totalMessages {
			msg, err := clientSW.RecvControl(ctx)
			if err != nil {
				recvErr <- err
				return
			}
			if msg.Resize == nil {
				recvErr <- context.Canceled
				return
			}
			clientGot <- msg.Resize.Width
		}
	})

	// Server accepts QUIC upgrade using BeforeCommit/Commit hooks exactly like Host Daemon.
	upgradeErr := make(chan error, 2)
	go func() {
		conn, err := listener.Accept(ctx)
		if err != nil {
			upgradeErr <- err
			return
		}
		upgradeErr <- AcceptQUICAuth(ctx, conn, func(token string) (QUICUpgradeHooks, error) {
			var pending *PendingUpgrade
			return QUICUpgradeHooks{
				BeforeCommit: func() error {
					var beginErr error
					pending, beginErr = serverSW.BeginUpgrade()
					return beginErr
				},
				Commit: func(sess *QUICSession) error {
					return pending.Commit(sess)
				},
				Abort: func() {
					if pending != nil {
						pending.Abort()
					}
				},
			}, nil
		})
	}()

	// Trigger client QUIC upgrade concurrently while both sides flood control frames.
	upgradeStarted := make(chan struct{})
	go func() {
		<-upgradeStarted
		pendingDial, err := DialQUIC(ctx, QUICDialConfig{
			Addr:       quicAddr,
			SPKISHA256: cert.SPKISHA256,
			Token:      "hot-upgrade",
		})
		if err != nil {
			upgradeErr <- err
			return
		}
		pendingSw, err := clientSW.BeginUpgrade()
		if err != nil {
			pendingDial.Abort()
			upgradeErr <- err
			return
		}
		quicSess, err := pendingDial.Commit(ctx)
		if err != nil {
			pendingSw.Abort()
			upgradeErr <- err
			return
		}
		upgradeErr <- pendingSw.Commit(quicSess)
	}()

	var sendWG sync.WaitGroup
	sendErr := make(chan error, 2)
	sendWG.Go(func() {
		for i := range totalMessages {
			if i == 25 {
				close(upgradeStarted)
			}
			err := clientSW.SendControl(ctx, protocol.ControlMessage{
				Type:   protocol.MessageTypeResize,
				Resize: &protocol.ResizeEvent{Width: i + 1, Height: 600},
			})
			if err != nil {
				sendErr <- err
				return
			}
		}
	})
	sendWG.Go(func() {
		for i := range totalMessages {
			err := serverSW.SendControl(ctx, protocol.ControlMessage{
				Type:   protocol.MessageTypeResize,
				Resize: &protocol.ResizeEvent{Width: 1000 + i + 1, Height: 600},
			})
			if err != nil {
				sendErr <- err
				return
			}
		}
	})

	sendWG.Wait()
	recvWG.Wait()

	close(sendErr)
	for err := range sendErr {
		if err != nil {
			t.Fatalf("concurrent SendControl() error across SSH->QUIC upgrade: %v", err)
		}
	}
	close(recvErr)
	for err := range recvErr {
		if err != nil {
			t.Fatalf("concurrent RecvControl() error across SSH->QUIC upgrade: %v", err)
		}
	}
	for range 2 {
		if err := <-upgradeErr; err != nil {
			t.Fatalf("QUIC hot-upgrade error: %v", err)
		}
	}

	for i := range totalMessages {
		if got := <-serverGot; got != i+1 {
			t.Fatalf("server control[%d] = %d, want %d (dropped or reordered across upgrade)", i, got, i+1)
		}
		if got := <-clientGot; got != 1000+i+1 {
			t.Fatalf("client control[%d] = %d, want %d (dropped or reordered across upgrade)", i, got, 1000+i+1)
		}
	}
}

func newTCPConnPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen() error = %v", err)
	}
	defer ln.Close()

	acceptCh := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			acceptCh <- c
		}
	}()

	clientConn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("net.Dial() error = %v", err)
	}
	serverConn := <-acceptCh
	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
	})
	return clientConn, serverConn
}
