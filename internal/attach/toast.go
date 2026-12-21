package attach

import (
	"sync"
	"time"

	"github.com/lw396/termcast-browser/internal/term"
)

const (
	defaultToastDuration = 2500 * time.Millisecond
	ctrlCQuitHintDelay   = 150 * time.Millisecond
	quitHintToastText    = "Ctrl+Q to quit"
	copiedToastText      = "Copied"
)

type toastController struct {
	topBar *term.TopBar

	mu             sync.Mutex
	timer          *time.Timer
	seq            uint64
	ctrlCHintTimer *time.Timer
	ctrlCHintSeq   uint64
	stopped        bool
}

func newToastController(topBar *term.TopBar) *toastController {
	return &toastController{topBar: topBar}
}

func (t *toastController) show(text string, alert bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.showLocked(text, alert)
}

func (t *toastController) showLocked(text string, alert bool) {
	if t.stopped {
		return
	}
	t.cancelCtrlCHintLocked()
	t.seq++
	seq := t.seq
	if t.timer != nil {
		t.timer.Stop()
	}
	t.topBar.SetToast(text, alert)
	_ = t.topBar.Render()
	t.timer = time.AfterFunc(defaultToastDuration, func() {
		t.clearIfCurrent(seq)
	})
}

func (t *toastController) showPersistent(text string, alert bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopped {
		return
	}
	t.cancelCtrlCHintLocked()
	t.seq++
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
	t.topBar.SetToast(text, alert)
	_ = t.topBar.Render()
}

func (t *toastController) clear() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopped {
		return
	}
	t.seq++
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
	t.topBar.ClearToast()
	_ = t.topBar.Render()
}

func (t *toastController) scheduleCtrlCQuitHint() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopped {
		return
	}
	t.cancelCtrlCHintLocked()
	seq := t.ctrlCHintSeq
	t.ctrlCHintTimer = time.AfterFunc(ctrlCQuitHintDelay, func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.stopped || t.ctrlCHintSeq != seq {
			return
		}
		t.showLocked(quitHintToastText, true)
	})
}

func (t *toastController) cancelCtrlCHintLocked() {
	t.ctrlCHintSeq++
	if t.ctrlCHintTimer != nil {
		t.ctrlCHintTimer.Stop()
		t.ctrlCHintTimer = nil
	}
}

func (t *toastController) clearIfCurrent(seq uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopped || t.seq != seq {
		return
	}
	t.topBar.ClearToast()
	_ = t.topBar.Render()
}

func (t *toastController) stop() {
	t.mu.Lock()
	t.stopped = true
	t.cancelCtrlCHintLocked()
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
	t.mu.Unlock()
}
