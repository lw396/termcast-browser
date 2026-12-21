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

func TestVideoRecoveryStateCoalescesBurstyPLIsAfterRecentKeyFrame(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rec := newVideoRecoveryState(recoveryConfig{
		now:              func() time.Time { return now },
		minPLIInterval:   250 * time.Millisecond,
		dropRecoverDelay: 120 * time.Millisecond,
	})
	defer rec.close()

	// First PLI with no prior keyframe executes immediately.
	if got := rec.requestPLI(false); got != recoveryNow {
		t.Fatalf("first requestPLI() = %v, want recoveryNow", got)
	}
	rec.noteKeyFrameSent()

	// Bursty PLIs within minPLIInterval all coalesce onto a single deferred timer.
	for i := range 5 {
		now = now.Add(15 * time.Millisecond)
		if got := rec.requestPLI(false); got != recoveryDeferred {
			t.Fatalf("burst requestPLI(%d) = %v, want recoveryDeferred", i, got)
		}
	}
	if rec.timerCh() == nil {
		t.Fatal("expected deferred PLI timer to be active")
	}

	if !rec.onTimerFired() {
		t.Fatal("onTimerFired() = false, want true")
	}
	if rec.onTimerFired() {
		t.Fatal("second onTimerFired() = true, want false")
	}
	if rec.timerCh() != nil {
		t.Fatal("expected timerCh() == nil after firing")
	}

	// Once minPLIInterval has elapsed after a keyframe, PLI executes immediately again.
	rec.noteKeyFrameSent()
	now = now.Add(300 * time.Millisecond)
	if got := rec.requestPLI(false); got != recoveryNow {
		t.Fatalf("post-cooldown requestPLI() = %v, want recoveryNow", got)
	}
}

func TestVideoRecoveryStateOrganicKeyFrameCancelsPendingRecovery(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rec := newVideoRecoveryState(recoveryConfig{
		now:              func() time.Time { return now },
		minPLIInterval:   250 * time.Millisecond,
		dropRecoverDelay: 120 * time.Millisecond,
	})
	defer rec.close()

	rec.noteKeyFrameSent()
	now = now.Add(20 * time.Millisecond)
	if got := rec.requestPLI(false); got != recoveryDeferred {
		t.Fatalf("requestPLI() = %v, want recoveryDeferred", got)
	}
	if rec.timerCh() == nil {
		t.Fatal("expected pending timer before organic keyframe")
	}

	// Organic keyframe (e.g. resize or GOP boundary) cancels deferred PLI.
	now = now.Add(40 * time.Millisecond)
	rec.noteKeyFrameSent()
	if rec.timerCh() != nil {
		t.Fatal("expected organic keyframe to cancel pending recovery timer")
	}
	if rec.onTimerFired() {
		t.Fatal("onTimerFired() after cancellation = true, want false")
	}
}

func TestVideoRecoveryStateDropAndPLICoalesceAndArmOnce(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rec := newVideoRecoveryState(recoveryConfig{
		now:              func() time.Time { return now },
		minPLIInterval:   250 * time.Millisecond,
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

	// Additional PLI coalesces without pushing fire time later.
	now = now.Add(10 * time.Millisecond)
	if got := rec.requestPLI(false); got != recoveryDeferred {
		t.Fatalf("requestPLI() after recent keyframe = %v, want recoveryDeferred", got)
	}
	if rec.pendingFireAt.After(firstFireAt) {
		t.Fatalf("coalesced fireAt moved later: %v > %v", rec.pendingFireAt, firstFireAt)
	}

	// Lossless idle PLI throttles and arms encoder keyframe only once until motion keyframe clears it.
	rec.noteLosslessSent()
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
