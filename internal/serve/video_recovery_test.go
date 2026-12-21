package serve

import (
	"sync/atomic"
	"testing"
	"time"
)

type stubKeyFrameRequester struct {
	calls atomic.Int32
}

func (s *stubKeyFrameRequester) RequestKeyFrame() {
	s.calls.Add(1)
}

func TestVideoRecoveryStateSuppressesBurstyPLIsAfterRecentKeyFrame(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rec := newVideoRecoveryState(recoveryConfig{
		now:              func() time.Time { return now },
		minPLIInterval:   160 * time.Millisecond,
		dropRecoverDelay: 120 * time.Millisecond,
	})
	defer rec.close()

	// First PLI with no prior keyframe executes immediately.
	if got := rec.requestPLI(false); got != recoveryNow {
		t.Fatalf("first requestPLI() = %v, want recoveryNow", got)
	}
	rec.noteKeyFrameSent()

	// Bursty/in-flight PLIs within minPLIInterval are suppressed without arming a deferred timer.
	for i := range 5 {
		now = now.Add(15 * time.Millisecond)
		if got := rec.requestPLI(false); got != recoverySuppressed {
			t.Fatalf("burst requestPLI(%d) = %v, want recoverySuppressed", i, got)
		}
		if rec.timerCh() != nil {
			t.Fatalf("burst requestPLI(%d) unexpectedly armed deferred recovery timer", i)
		}
	}

	// Once minPLIInterval has elapsed (e.g. viewer's 200ms retry), PLI executes immediately again.
	now = now.Add(125 * time.Millisecond) // total 200ms since keyframe
	if got := rec.requestPLI(false); got != recoveryNow {
		t.Fatalf("post-window retry requestPLI() = %v, want recoveryNow", got)
	}
}

func TestVideoRecoveryStateOrganicKeyFrameCancelsPendingDropRecovery(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rec := newVideoRecoveryState(recoveryConfig{
		now:              func() time.Time { return now },
		minPLIInterval:   160 * time.Millisecond,
		dropRecoverDelay: 120 * time.Millisecond,
	})
	defer rec.close()

	rec.noteKeyFrameSent()
	now = now.Add(20 * time.Millisecond)
	rec.noteDrop(true)
	if rec.timerCh() == nil {
		t.Fatal("expected pending drop-recovery timer before organic keyframe")
	}

	// Organic keyframe (e.g. resize or GOP boundary) cancels pending drop recovery.
	now = now.Add(40 * time.Millisecond)
	rec.noteKeyFrameSent()
	if rec.timerCh() != nil {
		t.Fatal("expected organic keyframe to cancel pending recovery timer")
	}
	if rec.onTimerFired() {
		t.Fatal("onTimerFired() after cancellation = true, want false")
	}
}

func TestVideoRecoveryStateDropPreservedAcrossSuppressedPLIAndArmOnce(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rec := newVideoRecoveryState(recoveryConfig{
		now:              func() time.Time { return now },
		minPLIInterval:   160 * time.Millisecond,
		dropRecoverDelay: 120 * time.Millisecond,
	})
	defer rec.close()

	rec.noteKeyFrameSent()
	now = now.Add(20 * time.Millisecond)
	rec.noteDrop(true)
	if rec.timerCh() == nil {
		t.Fatal("expected noteDrop(true) to arm recovery timer")
	}
	firstFireAt := rec.pendingFireAt

	// Suppressed PLI within window must neither cancel nor push out the pending drop-recovery timer.
	now = now.Add(10 * time.Millisecond)
	if got := rec.requestPLI(false); got != recoverySuppressed {
		t.Fatalf("requestPLI() after recent keyframe = %v, want recoverySuppressed", got)
	}
	if rec.timerCh() == nil {
		t.Fatal("suppressed PLI unexpectedly cancelled pending drop-recovery timer")
	}
	if !rec.pendingFireAt.Equal(firstFireAt) {
		t.Fatalf("suppressed PLI changed fireAt: got %v, want %v", rec.pendingFireAt, firstFireAt)
	}
	if !rec.onTimerFired() {
		t.Fatal("onTimerFired() = false, want true")
	}
	if rec.onTimerFired() {
		t.Fatal("second onTimerFired() = true, want false")
	}

	// Lossless idle PLI suppresses duplicates right after PNG and arms encoder keyframe only once.
	rec.noteLosslessSent()
	now = now.Add(30 * time.Millisecond)
	if got := rec.requestPLI(true); got != recoverySuppressed {
		t.Fatalf("idle lossless PLI within suppression window = %v, want recoverySuppressed", got)
	}
	req := &stubKeyFrameRequester{}
	rec.armKeyFrameOnce(req)
	rec.armKeyFrameOnce(req)
	if got := req.calls.Load(); got != 1 {
		t.Fatalf("armKeyFrameOnce called RequestKeyFrame %d times, want 1", got)
	}
	rec.noteKeyFrameSent()
	rec.armKeyFrameOnce(req)
	if got := req.calls.Load(); got != 2 {
		t.Fatalf("armKeyFrameOnce after keyframe called RequestKeyFrame %d times, want 2", got)
	}
}

func TestVideoRecoveryStateBackoffUnderRepeatedMotionRestarts(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rec := newVideoRecoveryState(recoveryConfig{
		now:              func() time.Time { return now },
		minPLIInterval:   160 * time.Millisecond,
		dropRecoverDelay: 120 * time.Millisecond,
		maxPLIBackoff:    2 * time.Second,
		calmWindow:       3 * time.Second,
	})
	defer rec.close()

	// First motion recovery still keeps base 160ms interval for fast single-drop retry.
	rec.noteMotionRecovery()
	rec.noteKeyFrameSent()
	now = now.Add(200 * time.Millisecond)
	if got := rec.requestPLI(false); got != recoveryNow {
		t.Fatalf("second PLI after 200ms = %v, want recoveryNow", got)
	}

	// Second consecutive motion recovery inside calmWindow doubles cooldown to 320ms.
	rec.noteMotionRecovery()
	rec.noteKeyFrameSent()
	now = now.Add(200 * time.Millisecond)
	if got := rec.requestPLI(false); got != recoverySuppressed {
		t.Fatalf("third PLI after 200ms during backoff = %v, want recoverySuppressed", got)
	}
	now = now.Add(150 * time.Millisecond) // 350ms >= 320ms
	if got := rec.requestPLI(false); got != recoveryNow {
		t.Fatalf("third PLI after 350ms = %v, want recoveryNow", got)
	}

	// Calm period resets backoff back to base 160ms.
	rec.noteMotionRecovery()
	rec.noteKeyFrameSent()
	now = now.Add(3100 * time.Millisecond)
	if got := rec.effectiveMotionCooldown(now); got != 160*time.Millisecond {
		t.Fatalf("cooldown after calm window = %v, want 160ms", got)
	}
}

