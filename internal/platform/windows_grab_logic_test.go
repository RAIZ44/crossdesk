package platform

// Tests for the OS-independent grab / repeat / watchdog logic of the Windows
// backend (windows_logic.go). No build tag: they run on any OS.

import (
	"testing"

	"github.com/RAIZ44/crossdesk/internal/keymap"
)

var (
	winTPark = winXY{960, 540}
	winTEdge = winXY{1919, 300} // where the crossing happened
)

// grabbedDelta runs one grabbed move through winGrabTrack and
// winMouseToEvent, the way the hook does.
func winTGrabbedMove(t *testing.T, tr *winGrabTrack, pt, cur winXY, warps []winXY) (dx, dy float64, deliver, repin, refresh bool) {
	t.Helper()
	base, repin, refresh := tr.move(pt, cur, true, winTPark, warps)
	g := winGrabView{on: true, baseX: base.x, baseY: base.y, repX: winTEdge.x, repY: winTEdge.y}
	ev, deliver, _, _ := winMouseToEvent(winWMMouseMove, pt.x, pt.y, 0, false, g, 0, 0, winTestRects)
	return ev.DX, ev.DY, deliver, repin, refresh
}

// Review #24: something else moved the real cursor to (100,100) while
// grabbed. Every following event used to report pt - park (-860,-440).
func TestWinGrabTrackExternalMove(t *testing.T) {
	var tr winGrabTrack
	if dx, dy, ok, repin, _ := winTGrabbedMove(t, &tr, winXY{963, 541}, winTPark, nil); !ok || dx != 3 || dy != 1 || repin {
		t.Fatalf("normal move: d=(%v,%v) ok=%v repin=%v", dx, dy, ok, repin)
	}
	// The cursor is moved to (100,100) behind our back. GetCursorPos in the
	// hook returns that pre-move position.
	dx, dy, ok, repin, _ := winTGrabbedMove(t, &tr, winXY{102, 101}, winXY{100, 100}, nil)
	if !ok || dx != 2 || dy != 1 || !repin {
		t.Fatalf("after external move: d=(%v,%v) ok=%v repin=%v", dx, dy, ok, repin)
	}
	// Re-pinned from inside the callback, so the next events start at park.
	for i := 0; i < 3; i++ {
		dx, dy, ok, repin, _ = winTGrabbedMove(t, &tr, winXY{962, 540}, winTPark, nil)
		if !ok || dx != 2 || dy != 0 || repin {
			t.Fatalf("event %d after re-pin: d=(%v,%v) ok=%v repin=%v", i, dx, dy, ok, repin)
		}
	}
}

// Review #24, display removed while grabbed: SetCursorPos(park) keeps
// landing on a clamped point. Deltas must stay true and a display refresh
// must be requested.
func TestWinGrabTrackUnreachablePark(t *testing.T) {
	var tr winGrabTrack
	clamped := winXY{500, 400}
	refreshed := false
	for i := 0; i < 2*winOffParkRefresh; i++ {
		dx, dy, ok, repin, refresh := winTGrabbedMove(t, &tr, winXY{clamped.x + 4, clamped.y - 1}, clamped, nil)
		if !ok || dx != 4 || dy != -1 || !repin {
			t.Fatalf("event %d: d=(%v,%v) ok=%v repin=%v", i, dx, dy, ok, repin)
		}
		refreshed = refreshed || refresh
	}
	if !refreshed {
		t.Fatal("no display refresh requested while the park point is unreachable")
	}
}

// Review #20 / #25: a move the system computed before the grab's warp (pt
// next to the crossing edge) is dispatched after it. It used to be read as
// pt - park, a half-screen jump.
func TestWinGrabTrackPreWarpRace(t *testing.T) {
	tr := winGrabTrack{epoch: 1}
	dx, dy, ok, _, _ := winTGrabbedMove(t, &tr, winXY{1925, 302}, winTPark, []winXY{winTEdge})
	if !ok || dx != 6 || dy != 2 {
		t.Fatalf("stale pre-warp event: d=(%v,%v) ok=%v, want (6,2)", dx, dy, ok)
	}
	dx, dy, ok, _, _ = winTGrabbedMove(t, &tr, winXY{965, 539}, winTPark, nil)
	if !ok || dx != 5 || dy != -1 {
		t.Fatalf("next event: d=(%v,%v)", dx, dy)
	}

	// The first event after the warp may just as well be post-warp.
	tr = winGrabTrack{epoch: 2}
	dx, dy, ok, _, _ = winTGrabbedMove(t, &tr, winXY{964, 539}, winTPark, []winXY{winTEdge})
	if !ok || dx != 4 || dy != -1 {
		t.Fatalf("post-warp first event: d=(%v,%v)", dx, dy)
	}

	// Pushing hard into the left edge of a 2560-wide display (review #20).
	tr = winGrabTrack{epoch: 3}
	park := winXY{1280, 720}
	base, _, _ := tr.move(winXY{0, 700}, park, true, park, []winXY{{0, 701}})
	if base != (winXY{0, 701}) {
		t.Fatalf("left edge stale event measured from %v", base)
	}

	// The warp itself raced with the event (off-hook-thread grab): the
	// cursor had not moved yet, GetCursorPos is the edge, delta is true and
	// the hook pins the cursor.
	tr = winGrabTrack{epoch: 4}
	base, repin, _ := tr.move(winXY{1925, 300}, winTEdge, true, winTPark, nil)
	if base != winTEdge || !repin {
		t.Fatalf("pre-warp cursor: base=%v repin=%v", base, repin)
	}
}

// The first grabbed move was computed from park (the grab's warp had landed),
// but GetCursorPos in the hook still returned the crossing point. Measured
// from the edge, the warp itself became a half-screen jump back toward the
// edge the user had just crossed, which threw the cursor straight back across
// the seam ("stuck" bouncing at the edge, re-entering at frac 0.5).
func TestWinGrabTrackFirstMoveLaggingCursorPos(t *testing.T) {
	for i, warps := range [][]winXY{nil, {winTEdge}} {
		tr := winGrabTrack{epoch: uint64(10 + i)}
		dx, dy, ok, _, _ := winTGrabbedMove(t, &tr, winXY{957, 541}, winTEdge, warps)
		if !ok || dx != -3 || dy != 1 {
			t.Fatalf("warps=%v: first move after grab d=(%v,%v) ok=%v, want (-3,1)", warps, dx, dy, ok)
		}
	}
}

func TestWinGrabTrackCursorPosFailure(t *testing.T) {
	var tr winGrabTrack
	base, repin, _ := tr.move(winXY{962, 541}, winXY{}, false, winTPark, nil)
	if base != winTPark || repin {
		t.Fatalf("GetCursorPos failure: base=%v repin=%v", base, repin)
	}
}

// The ungrab counterpart: after SetGrab(false) / WarpCursor, a move computed
// from the old park point must be suppressed or it moves the cursor back to
// the display center.
func TestWinUngrabbedStale(t *testing.T) {
	cur := winTEdge // where the ungrab warped to
	base, stale := winUngrabbedStale(winXY{963, 541}, cur, []winXY{winTPark})
	if !stale || base != winTPark {
		t.Fatalf("stale: base=%v stale=%v", base, stale)
	}
	if _, stale = winUngrabbedStale(winXY{1915, 301}, cur, []winXY{winTPark}); stale {
		t.Fatal("post-warp move classified stale")
	}
	// Ungrab followed by the core's WarpCursor: two origins.
	entry := winXY{1918, 700}
	base, stale = winUngrabbedStale(winXY{1916, 302}, entry, []winXY{winTPark, winTEdge})
	if !stale || base != winTEdge {
		t.Fatalf("second warp origin: base=%v stale=%v", base, stale)
	}
}

func TestWinGrabLogicNoAllocs(t *testing.T) {
	var tr winGrabTrack
	warps := []winXY{winTEdge, {5, 5}}
	n := testing.AllocsPerRun(100, func() {
		tr.move(winXY{962, 541}, winXY{100, 100}, true, winTPark, warps)
		winUngrabbedStale(winXY{962, 541}, winTEdge, warps)
	})
	if n != 0 {
		t.Fatalf("%v allocations per hook event", n)
	}
}

func TestWinKeyRepeat(t *testing.T) {
	const a, b = 0x41, 0x42
	cases := []struct {
		name                string
		wasDown             bool
		vk, lastVK, t, last uint32
		have, want          bool
	}{
		{"fresh press", false, a, a, 1000, 900, true, false},
		{"typematic", true, a, a, 1033, 1000, true, true},
		{"first repeat after 1s delay", true, a, a, 2000, 1000, true, true},
		{"missed key-up, pressed again much later", true, a, a, 60000, 1000, true, false},
		{"another key pressed since", true, a, b, 1033, 1000, true, false},
		{"no previous down", true, a, 0, 1033, 0, false, false},
		{"tick wrap", true, a, a, 10, 0xFFFFFFF0, true, true},
		{"clock went backwards", true, a, a, 900, 1000, true, false},
	}
	for _, c := range cases {
		if got := winKeyRepeat(c.wasDown, c.vk, c.lastVK, c.t, c.last, c.have); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

// winTWatch drives a watchdog with a scripted clock.
func winTWatch(w *winWatchdog, now, lastInput, lastHook uint32) bool {
	return w.step(now, lastInput, lastHook)
}

func TestWinWatchdog(t *testing.T) {
	const tick = winWatchdogTickMS

	t.Run("healthy hooks never trip", func(t *testing.T) {
		var w winWatchdog
		for now := uint32(10000); now < 20000; now += tick {
			// Continuous input, each event seen by the hook.
			if winTWatch(&w, now, now-3, now-2) {
				t.Fatalf("tripped at %d", now)
			}
		}
	})
	t.Run("idle hooks and no input never trip", func(t *testing.T) {
		var w winWatchdog
		for now := uint32(10000); now < 20000; now += tick {
			if winTWatch(&w, now, 9000, 9000) {
				t.Fatalf("tripped at %d", now)
			}
		}
	})
	t.Run("input sampled before the hook ran", func(t *testing.T) {
		var w winWatchdog
		// Hooks silent since 5000 (idle), input at 9999 not yet seen.
		if winTWatch(&w, 10000, 9999, 5000) {
			t.Fatal("tripped on the first sample")
		}
		// By the next tick the hook has seen it.
		if winTWatch(&w, 10000+tick, 9999, 10000) {
			t.Fatal("tripped although the hook caught up")
		}
	})
	t.Run("typing into an elevated window", func(t *testing.T) {
		var w winWatchdog
		const lastHook = 10000 // grab start; the hooks see nothing after it
		tripped := uint32(0)
		for now := uint32(10000 + tick); now <= 13000; now += tick {
			if winTWatch(&w, now, now-20, lastHook) {
				tripped = now
				break
			}
		}
		if tripped == 0 || tripped-lastHook < winHookSilenceMS || tripped-lastHook > winHookSilenceMS+2*tick {
			t.Fatalf("tripped at +%d ms, want about %d", tripped-lastHook, winHookSilenceMS)
		}
	})
	t.Run("one unseen key after a long idle", func(t *testing.T) {
		var w winWatchdog
		if winTWatch(&w, 30000, 29990, 10000) {
			t.Fatal("tripped before the input was a tick old")
		}
		if !winTWatch(&w, 30000+tick, 29990, 10000) {
			t.Fatal("did not trip")
		}
	})
	t.Run("tick count wrap", func(t *testing.T) {
		var w winWatchdog
		base := uint32(0xFFFFFF00)
		winTWatch(&w, base+2000, base+1990, base)
		if !winTWatch(&w, base+2000+tick, base+1990, base) {
			t.Fatal("did not trip across the wrap")
		}
	})
}

func TestWinSIDLastSubAuthority(t *testing.T) {
	high := []byte{1, 1, 0, 0, 0, 0, 0, 16, 0x00, 0x30, 0, 0} // S-1-16-12288
	if rid, ok := winSIDLastSubAuthority(high); !ok || rid != winIntegrityHigh {
		t.Fatalf("S-1-16-12288 = %#x %v", rid, ok)
	}
	two := []byte{1, 2, 0, 0, 0, 0, 0, 5, 0x20, 0, 0, 0, 0x21, 0x02, 0, 0} // S-1-5-32-545
	if rid, ok := winSIDLastSubAuthority(two); !ok || rid != 545 {
		t.Fatalf("S-1-5-32-545 = %d %v", rid, ok)
	}
	for _, bad := range [][]byte{nil, high[:11], {2, 1, 0, 0, 0, 0, 0, 16, 0, 0x30, 0, 0}, {1, 0, 0, 0, 0, 0, 0, 16}} {
		if _, ok := winSIDLastSubAuthority(bad); ok {
			t.Errorf("accepted %v", bad)
		}
	}
}

func TestWinForegroundOutranks(t *testing.T) {
	cases := []struct {
		fg      uint32
		fgKnown bool
		own     uint32
		ownOK   bool
		want    bool
	}{
		{winIntegrityHigh, true, winIntegrityMedium, true, true},
		{winIntegrityMedium, true, winIntegrityMedium, true, false},
		{winIntegrityHigh, true, winIntegrityHigh, true, false},
		{0x1000, true, winIntegrityMedium, true, false}, // low IL (sandboxed) app
		{0, false, winIntegrityMedium, true, true},      // token unreadable: elevated
		{0, false, winIntegrityHigh, true, false},       // we are elevated ourselves
		{0, false, 0, false, true},
	}
	for _, c := range cases {
		if got := winForegroundOutranks(c.fg, c.fgKnown, c.own, c.ownOK); got != c.want {
			t.Errorf("%+v: got %v", c, got)
		}
	}
}

func TestWinQuickEditOff(t *testing.T) {
	// Default conhost input mode: PROCESSED|LINE|ECHO|INSERT|QUICK_EDIT|EXTENDED|AUTO_POSITION.
	n, ch := winQuickEditOff(0x01F7)
	if !ch || n&winEnableQuickEditMode != 0 || n&winEnableExtendedFlags == 0 || n&0x0001 == 0 {
		t.Fatalf("mode %#x changed=%v", n, ch)
	}
	if _, ch = winQuickEditOff(n); ch {
		t.Fatal("second call changed the mode again")
	}
}

func TestWinCtrlComboRecent(t *testing.T) {
	const ms = int64(1e6)
	now := int64(1_000_000) * ms
	if winCtrlComboRecent(now, 0) {
		t.Error("never injected")
	}
	if !winCtrlComboRecent(now, now-100*ms) {
		t.Error("100ms ago")
	}
	if winCtrlComboRecent(now, now-600*ms) {
		t.Error("600ms ago")
	}
	if winCtrlComboRecent(now, now+ms) {
		t.Error("future")
	}
	if !winIsCtrlHID(keymap.LeftCtrl) || !winIsCtrlHID(keymap.RightCtrl) || winIsCtrlHID(keymap.KeyC) {
		t.Error("winIsCtrlHID")
	}
}

func TestWinKeypadVKs(t *testing.T) {
	cases := []struct {
		hid     uint16
		on, off uint16
	}{
		{keymap.Keypad1, 0x61, 0x23},
		{keymap.Keypad5, 0x65, 0x0C},
		{keymap.Keypad9, 0x69, 0x21},
		{keymap.Keypad0, 0x60, 0x2D},
		{keymap.KeypadPeriod, 0x6E, 0x2E},
	}
	for _, c := range cases {
		on, off, ok := winKeypadVKs(c.hid)
		if !ok || on != c.on || off != c.off {
			t.Errorf("hid %#x: %#x %#x %v", c.hid, on, off, ok)
		}
	}
	if _, _, ok := winKeypadVKs(keymap.KeypadEnter); ok {
		t.Error("keypad Enter has no NumLock variants")
	}
	if l, top, sz := winGrabWindowRect(960, 540); l+sz/2 != 960 || top+sz/2 != 540 || sz != winGrabWindowSize {
		t.Errorf("grab window rect %d,%d,%d", l, top, sz)
	}
}
