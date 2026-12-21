package attach

import (
	"bytes"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lw396/termcast-browser/internal/term"
)

type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestToastControllerShowClearAndStop(t *testing.T) {
	out := &safeBuffer{}
	bar := term.NewTopBar(out)
	bar.SetWidth(80)

	tc := newToastController(bar)
	defer tc.stop()

	tc.showPersistent("Reconnecting…", true)
	if !strings.Contains(out.String(), "Reconnecting…") {
		t.Fatalf("output missing persistent toast: %q", out.String())
	}

	tc.clear()
	tc.show(copiedToastText, false)
	if !strings.Contains(out.String(), copiedToastText) {
		t.Fatalf("output missing transient toast: %q", out.String())
	}

	tc.scheduleCtrlCQuitHint()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(out.String(), quitHintToastText) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !strings.Contains(out.String(), quitHintToastText) {
		t.Fatalf("output missing Ctrl+C quit hint after delay")
	}

	tc.stop()
	before := len(out.String())
	tc.show("ignored-after-stop", false)
	if len(out.String()) != before {
		t.Fatalf("toast wrote output after stop")
	}
}
