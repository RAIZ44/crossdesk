package core

import (
	"testing"

	"github.com/RAIZ44/crossdesk/internal/proto"
)

// The platform ended the grab on its own (Windows hook watchdog): the core
// must stop forwarding, tell the peer to stand down and go Local without
// reporting a failed ungrab.
func TestGrabLostWhileControllingReturnsLocal(t *testing.T) {
	h := macReady(t)
	h.cross(491)
	h.plat.loseGrab()
	h.expect(proto.TReleaseAll) // within a poll interval
	if m := h.expect(proto.TLeave); m.Frac >= 0 {
		t.Errorf("leave frac = %v, want < 0", m.Frac)
	}
	h.waitState(StateLocal)
	if n := h.logContains("ungrab failed"); n != 0 {
		t.Errorf("logged %d 'ungrab failed' lines for a platform-ended grab", n)
	}
	if h.plat.GrabLost() {
		t.Error("the loss report was never consumed by a SetGrab call")
	}
}

// A stale loss report surfacing at the next grab must not block switching.
func TestStaleGrabLossDoesNotBlockSwitch(t *testing.T) {
	h := macReady(t)
	h.plat.mu.Lock()
	h.plat.lost = true
	h.plat.mu.Unlock()
	h.cross(491)
	h.waitState(StateControlling)
	if !h.plat.isGrabbed() {
		t.Fatal("not grabbed after the retry")
	}
}
