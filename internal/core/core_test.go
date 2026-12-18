package core

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/RAIZ44/crossdesk/internal/platform"
	"github.com/RAIZ44/crossdesk/internal/proto"
)

const hidA, hidB, hidC = 0x04, 0x05, 0x06

func macConfig() Config {
	cfg := DefaultConfig()
	cfg.PeerSide = proto.SideRight
	cfg.ClipboardSync = false
	cfg.Name = "mac"
	return cfg
}

func winConfig() Config {
	cfg := DefaultConfig()
	cfg.PeerSide = proto.SideLeft
	cfg.ClipboardSync = false
	cfg.Name = "win"
	return cfg
}

// macReady returns a Mac core (peer to the right) connected to a Windows
// test peer whose Hello has been processed.
func macReady(t *testing.T) *harness {
	t.Helper()
	h := startCore(t, newFakePlat("darwin", macMain), macConfig())
	h.connect()
	h.hello("windows", proto.SideLeft, 1440)
	return h
}

// winReady returns a Windows core (peer to the left) controlled by a Mac peer.
func winReady(t *testing.T, cfg Config) *harness {
	t.Helper()
	h := startCore(t, newFakePlat("windows", rect(0, 0, 2560, 1440)), cfg)
	h.connect()
	h.hello("darwin", proto.SideRight, 982)
	return h
}

// cross pushes the Mac cursor through the right edge at y and returns Enter.
func (h *harness) cross(y float64) proto.Message {
	h.t.Helper()
	h.plat.move(1511, y, 4, 0)
	m := h.expect(proto.TEnter)
	h.waitState(StateControlling)
	if !h.plat.isGrabbed() {
		h.t.Fatal("not grabbed after crossing")
	}
	return m
}

func TestLocalControllingRoundTrip(t *testing.T) {
	h := macReady(t)
	// Moving inside the screen does nothing.
	h.plat.move(1000, 491, 4, 0)
	h.settle()
	h.expectNone()

	enter := h.cross(491)
	if math.Abs(enter.Frac-0.5) > 1e-9 {
		t.Fatalf("enter frac = %v, want 0.5", enter.Frac)
	}
	// Parked away from the edge (centre of the display).
	if c := h.plat.cur(); c != pt(756, 491) {
		t.Errorf("park point = %v", c)
	}

	// Relative motion is forwarded as-is.
	h.plat.move(756, 491, 7, -3)
	m := h.expect(proto.TMouseMove)
	if m.DX != 7 || m.DY != -3 {
		t.Errorf("forwarded move = %v,%v", m.DX, m.DY)
	}
	// Scroll and buttons are forwarded.
	h.plat.emit(platform.Event{Type: platform.EvScroll, DY: 120})
	if m := h.expect(proto.TScroll); m.DY != 120 {
		t.Errorf("scroll = %+v", m)
	}
	h.plat.button(platform.BtnLeft, true)
	if m := h.expect(proto.TButton); m.Button != uint8(platform.BtnLeft) || !m.Down {
		t.Errorf("button = %+v", m)
	}
	h.plat.button(platform.BtnLeft, false)
	h.expect(proto.TButton)

	// Peer says the cursor came back at frac 0.25.
	h.peer.Send(proto.Message{Type: proto.TLeave, Frac: 0.25})
	h.waitState(StateLocal)
	if h.plat.isGrabbed() {
		t.Fatal("still grabbed after Leave")
	}
	want := EntryPoint([]platform.Rect{macMain}, proto.SideRight, 0.25)
	if c := h.plat.cur(); c != want || c != pt(1510, 245.5) {
		t.Errorf("warped to %v, want %v", c, want)
	}
	if !strings.HasSuffix(h.plat.callLog(), "grab(false) warp(1510,245.5)") {
		t.Errorf("call order: %s", h.plat.callLog())
	}

	// Immediately pushing back out does not re-trigger (cooldown). The
	// return warp put the cursor off the edge, so once the cooldown has
	// passed, pushing out again crosses even if the cursor never left the
	// edge in between (it must not stay stuck there).
	h.plat.move(1511, 245, 2, 0)
	h.settle()
	h.expectNone()
	h.clk.Advance(200 * time.Millisecond)
	h.plat.move(1511, 246, 2, 0)
	if m := h.expect(proto.TEnter); math.Abs(m.Frac-246.0/982) > 1e-9 {
		t.Errorf("second enter frac = %v", m.Frac)
	}
}

func TestReturnLeftOnEdgeMustLeaveEdge(t *testing.T) {
	// If the cursor ends up ON the edge after returning (here: a takeover
	// Leave while the park point sits on the edge of a tiny display), it
	// must first be seen off the edge before it may cross again.
	h := macReady(t)
	h.cross(491)
	h.plat.mu.Lock()
	h.plat.cursor = pt(1511, 300)
	h.plat.mu.Unlock()
	h.peer.Send(proto.Message{Type: proto.TLeave, Frac: -1})
	h.waitState(StateLocal)
	h.clk.Advance(time.Second)
	h.plat.move(1511, 301, 3, 0)
	h.settle()
	h.expectNone()
	h.plat.move(1500, 301, -11, 0)
	h.plat.move(1511, 301, 11, 0)
	h.expect(proto.TEnter)
}

func TestCooldownAloneDoesNotArm(t *testing.T) {
	h := macReady(t)
	h.cross(491)
	h.peer.Send(proto.Message{Type: proto.TLeave, Frac: 0.5})
	h.waitState(StateLocal)
	// Off the edge but within the cooldown: still not armed.
	h.plat.move(1505, 491, -5, 0)
	h.plat.move(1511, 491, 6, 0)
	h.settle()
	h.expectNone()
}

func TestNoTriggerWithoutOutwardMotion(t *testing.T) {
	h := macReady(t)
	h.plat.move(1511, 300, 0, 0) // arrived on the edge "by jump" with no lastPos
	h.plat.move(1511, 310, 0, 10)
	h.settle()
	h.expectNone()
	// Arriving on the edge from inside with zero reported motion (Windows
	// pinned behaviour) does trigger.
	h.plat.move(1400, 320, 0, 0)
	h.plat.move(1511, 320, 0, 0)
	h.expect(proto.TEnter)
}

func TestButtonHeldPreventsCrossing(t *testing.T) {
	h := macReady(t)
	h.plat.button(platform.BtnLeft, true) // dragging a window
	h.plat.move(1511, 491, 5, 0)
	h.settle()
	h.expectNone()
	if h.core.State() != StateLocal || h.plat.isGrabbed() {
		t.Fatal("crossed while a button was held")
	}
	h.plat.button(platform.BtnLeft, false)
	h.plat.move(1511, 491, 5, 0)
	h.expect(proto.TEnter)
}

func TestCornerDoesNotCross(t *testing.T) {
	h := macReady(t)
	h.plat.move(1511, 2, 5, 0)
	h.plat.move(1511, 978, 5, 0)
	h.settle()
	h.expectNone()
}

func TestNoSwitchBeforeHello(t *testing.T) {
	h := startCore(t, newFakePlat("darwin", macMain), macConfig())
	// No session at all.
	h.plat.move(1511, 491, 5, 0)
	h.settle()
	if h.plat.isGrabbed() {
		t.Fatal("grabbed with no session")
	}
	h.connect()
	h.plat.move(1511, 491, 5, 0)
	h.settle()
	h.expectNone()
	if h.plat.isGrabbed() || h.core.State() != StateLocal {
		t.Fatal("switched before peer Hello")
	}
	// The hotkey is also inert before Hello.
	pressHotkey(h.plat)
	h.settle()
	h.expectNone()
	releaseHotkey(h.plat)

	h.hello("windows", proto.SideLeft, 1440)
	h.plat.move(1400, 491, -5, 0)
	h.plat.move(1511, 491, 5, 0)
	h.expect(proto.TEnter)
}

func TestPeerSideLearnedFromHello(t *testing.T) {
	cfg := macConfig()
	cfg.PeerSide = proto.SideNone
	h := startCore(t, newFakePlat("darwin", macMain), cfg)
	h.connect()
	// The peer says "the Mac is to my left" => the peer is to my right.
	h.hello("windows", proto.SideLeft, 1440)
	h.plat.move(0, 491, -5, 0) // left edge: nothing there
	h.settle()
	h.expectNone()
	h.plat.move(1511, 491, 5, 0)
	h.expect(proto.TEnter)
	h.waitLog("learned layout")
	if h.logContains("learned layout") != 1 {
		t.Error("expected one log line about the learned side")
	}
}

func TestPeerSideUnresolved(t *testing.T) {
	cfg := macConfig()
	cfg.PeerSide = proto.SideNone
	h := startCore(t, newFakePlat("darwin", macMain), cfg)
	h.connect()
	h.peer.Send(proto.Message{Type: proto.THello, Version: proto.Version, OS: "windows", ScreenH: 1440})
	h.settle()
	eventually(t, "error log", func() bool { return h.logContains("--peer-side") == 1 })
	for _, p := range []platform.Point{pt(1511, 491), pt(0, 491), pt(700, 0), pt(700, 981)} {
		h.plat.move(p.X, p.Y, 3, 3)
		h.plat.move(p.X, p.Y, -3, -3)
	}
	h.settle()
	h.expectNone()
	if h.logContains("--peer-side") != 1 {
		t.Error("misconfiguration must be logged exactly once")
	}
	// A peer Enter is ignored too (we do not know which edge to use).
	h.peer.Send(proto.Message{Type: proto.TEnter, Frac: 0.5})
	h.settle()
	if h.core.State() != StateLocal {
		t.Fatal("entered Controlled with unresolved side")
	}
}

func TestPeerSideInconsistentUsesMine(t *testing.T) {
	h := startCore(t, newFakePlat("darwin", macMain), macConfig())
	h.connect()
	h.hello("windows", proto.SideTop, 1440) // should have been left
	h.waitLog("inconsistent layout")
	// A repeated Hello (e.g. the peer's screen changed) does not warn again.
	h.peer.Send(proto.Message{Type: proto.THello, Version: proto.Version, OS: "windows", PeerSide: proto.SideTop, ScreenH: 1200})
	h.settle()
	h.waitLog("peer screen height is now 1200")
	if h.logContains("inconsistent layout") != 1 {
		t.Error("expected one inconsistency warning")
	}
	h.plat.move(1511, 491, 5, 0)
	h.expect(proto.TEnter)
}

func TestKeysHeldAcrossGrabBoundary(t *testing.T) {
	h := macReady(t)
	h.plat.key(hidLeftShift, true) // modifier held before crossing
	h.plat.key(hidC, true)         // non-modifier held before crossing
	h.cross(491)
	// The held modifier is forwarded right after Enter (Shift-drag works);
	// the held non-modifier is not.
	if m := h.expect(proto.TKey); m.HID != hidLeftShift || !m.Down {
		t.Fatalf("got %+v, want shift down after Enter", m)
	}

	h.plat.key(hidA, true)
	if m := h.expect(proto.TKey); m.HID != hidA || !m.Down {
		t.Fatalf("got %+v", m)
	}
	h.plat.repeat(hidA) // OS auto-repeat: forwarded as another down
	if m := h.expect(proto.TKey); m.HID != hidA || !m.Down {
		t.Fatalf("repeat: got %+v", m)
	}
	h.plat.repeat(hidC) // repeat of a key whose down was not forwarded: dropped
	h.plat.key(hidA, false)
	if m := h.expect(proto.TKey); m.HID != hidA || m.Down {
		t.Fatalf("got %+v", m)
	}
	h.plat.key(hidLeftShift, false) // forwarded (and repaired locally later)
	if m := h.expect(proto.TKey); m.HID != hidLeftShift || m.Down {
		t.Fatalf("got %+v, want shift up", m)
	}
	h.plat.key(hidC, false) // pressed before the grab: not forwarded
	h.plat.key(hidB, true)  // still held when we return
	if m := h.expect(proto.TKey); m.HID != hidB || !m.Down {
		t.Fatalf("got %+v (c-up must not be forwarded)", m)
	}
	h.settle()
	if len(h.plat.injected()) != 0 {
		t.Fatalf("injected locally while grabbed: %v", h.plat.injected())
	}

	h.peer.Send(proto.Message{Type: proto.TLeave, Frac: 0.5})
	// Controller releases what it forwarded so the peer has nothing stuck.
	if m := h.expect(proto.TKey); m.HID != hidB || m.Down {
		t.Fatalf("expected b-up on leave, got %+v", m)
	}
	h.waitState(StateLocal)
	// ... and injects the c-up and shift-up locally AFTER ungrabbing,
	// non-modifier first, so the local OS has nothing stuck.
	eventually(t, "local ups", func() bool { return len(h.plat.injected()) == 2 })
	k := h.plat.injected()
	if k[0] != (injKey{hidC, false}) || k[1] != (injKey{hidLeftShift, false}) {
		t.Fatalf("local injects = %+v", k)
	}
	log := h.plat.callLog()
	if strings.Index(log, "grab(false)") > strings.Index(log, "key(0x6,false)") {
		t.Errorf("local key-up injected before ungrab: %s", log)
	}
	// Releasing b locally afterwards is not forwarded.
	h.plat.key(hidB, false)
	h.settle()
	h.expectNone()
}

func TestHeldModifierStillHeldOnReturn(t *testing.T) {
	// Cmd held while crossing and still held when coming back: the peer gets
	// its up, the local OS (which saw the down) is left alone and receives
	// the physical up normally.
	h := macReady(t)
	h.plat.key(hidLeftGUI, true)
	h.cross(491)
	if m := h.expect(proto.TKey); m.HID != hidLeftGUI || !m.Down {
		t.Fatalf("got %+v", m)
	}
	h.peer.Send(proto.Message{Type: proto.TLeave, Frac: 0.5})
	if m := h.expect(proto.TKey); m.HID != hidLeftGUI || m.Down {
		t.Fatalf("got %+v, want cmd up to peer", m)
	}
	h.waitState(StateLocal)
	h.settle()
	if k := h.plat.injected(); len(k) != 0 {
		t.Fatalf("local injects = %+v", k)
	}
	h.plat.key(hidLeftGUI, false)
	h.settle()
	h.expectNone()
}

func TestHotkeyEntryDoesNotForwardChord(t *testing.T) {
	h := macReady(t)
	pressHotkey(h.plat)
	h.expect(proto.TEnter)
	h.settle()
	h.expectNone() // the chord's modifiers are not forwarded on Enter
	// Holding the chord: Escape auto-repeats must not toggle back.
	h.plat.repeat(hidEscape)
	h.settle()
	if h.core.State() != StateControlling {
		t.Fatal("escape auto-repeat fired the hotkey")
	}
	h.expectNone()
}

func TestKeyPressedAgainDuringGrab(t *testing.T) {
	h := macReady(t)
	h.plat.key(hidA, true)
	h.cross(491)
	h.plat.key(hidA, false) // local up deferred
	h.plat.key(hidA, true)  // new press: forwarded
	if m := h.expect(proto.TKey); m.HID != hidA || !m.Down {
		t.Fatalf("got %+v", m)
	}
	h.plat.key(hidA, false)
	if m := h.expect(proto.TKey); m.HID != hidA || m.Down {
		t.Fatalf("got %+v", m)
	}
	h.peer.Send(proto.Message{Type: proto.TLeave, Frac: -1})
	h.waitState(StateLocal)
	eventually(t, "deferred local up", func() bool { return len(h.plat.injected()) == 1 })
	// Takeover Leave: no warp.
	if w := h.plat.warps; len(w) != 0 {
		t.Errorf("warped on takeover leave: %v", w)
	}
}

func TestDisconnectWhileControlling(t *testing.T) {
	h := macReady(t)
	h.plat.key(hidLeftGUI, true)
	h.cross(491)
	h.expect(proto.TKey) // cmd down, forwarded on Enter
	h.plat.key(hidLeftGUI, false)
	h.expect(proto.TKey) // cmd up
	h.plat.key(hidA, true)
	h.expect(proto.TKey)
	h.settle()
	h.peer.kill()
	h.waitState(StateLocal)
	if h.plat.isGrabbed() {
		t.Fatal("still grabbed after disconnect")
	}
	eventually(t, "local cmd up", func() bool { return len(h.plat.injected()) == 1 })
	if k := h.plat.injected()[0]; k != (injKey{hidLeftGUI, false}) {
		t.Errorf("local inject = %+v", k)
	}
	// With no session, the edge does nothing.
	h.clk.Advance(time.Second)
	h.plat.move(1400, 491, -5, 0)
	h.plat.move(1511, 491, 5, 0)
	h.settle()
	if h.plat.isGrabbed() {
		t.Fatal("grabbed without a session")
	}
}

func TestDisconnectWhileControlled(t *testing.T) {
	h := winReady(t, winConfig())
	h.peer.Send(proto.Message{Type: proto.TEnter, Frac: 0.5})
	h.waitState(StateControlled)
	h.peer.Send(proto.Message{Type: proto.TKey, HID: hidLeftGUI, Down: true})
	h.peer.Send(proto.Message{Type: proto.TKey, HID: hidC, Down: true})
	h.peer.Send(proto.Message{Type: proto.TButton, Button: uint8(platform.BtnLeft), Down: true})
	eventually(t, "injections", func() bool { return h.plat.anyDown() != "" && len(h.plat.injected()) == 2 })
	h.peer.kill()
	h.waitState(StateLocal)
	eventually(t, "released", func() bool { return h.plat.anyDown() == "" })
	// Non-modifier released before the modifier.
	k := h.plat.injected()
	if len(k) != 4 || k[2] != (injKey{hidC, false}) || k[3] != (injKey{hidLeftCtrl, false}) {
		t.Errorf("injections = %+v", k)
	}
}

func TestControlledMotionAndLeave(t *testing.T) {
	h := winReady(t, winConfig())
	h.peer.Send(proto.Message{Type: proto.TEnter, Frac: 0.5})
	h.waitState(StateControlled)
	if c := h.plat.cur(); c != pt(1, 720) {
		t.Fatalf("entry warp = %v", c)
	}
	// Scaled by myH/peerH = 1440/982.
	h.peer.Send(proto.Message{Type: proto.TMouseMove, DX: 100, DY: 0})
	scale := 1440.0 / 982
	eventually(t, "move", func() bool { return math.Abs(h.plat.cur().X-(1+100*scale)) < 1e-3 })

	// Hitting the top edge clamps; it never leaves.
	h.peer.Send(proto.Message{Type: proto.TMouseMove, DX: 0, DY: -5000})
	eventually(t, "clamped top", func() bool { return h.plat.cur().Y == 0 })
	h.peer.Send(proto.Message{Type: proto.TMouseMove, DX: 0, DY: -50})
	h.settle()
	if h.core.State() != StateControlled {
		t.Fatal("left through a non-peer edge")
	}
	// Right edge clamps as well.
	h.peer.Send(proto.Message{Type: proto.TMouseMove, DX: 99999, DY: 700})
	eventually(t, "clamped right", func() bool { return h.plat.cur().X == 2559 })
	h.settle()
	if h.core.State() != StateControlled {
		t.Fatal("left through the right edge")
	}

	// Remote key: injected (darwin peer => Cmd/Ctrl swap).
	h.peer.Send(proto.Message{Type: proto.TKey, HID: hidA, Down: true})
	eventually(t, "key", func() bool { return len(h.plat.injected()) == 1 })

	// Back to the left edge at the same height and out.
	h.peer.Send(proto.Message{Type: proto.TMouseMove, DX: -99999, DY: 0})
	m := h.expect(proto.TLeave)
	if want := 700 * scale / 1440; math.Abs(m.Frac-want) > 1e-6 {
		t.Errorf("leave frac = %v, want ~%v (y=%v)", m.Frac, want, h.plat.cur().Y)
	}
	h.waitState(StateLocal)
	eventually(t, "released", func() bool { return h.plat.anyDown() == "" })
	// Further remote input is ignored while Local.
	h.peer.Send(proto.Message{Type: proto.TKey, HID: hidB, Down: true})
	h.peer.Send(proto.Message{Type: proto.TMouseMove, DX: 50, DY: 0})
	h.settle()
	if n := len(h.plat.injected()); n != 2 {
		t.Errorf("injected while Local: %+v", h.plat.injected())
	}
}

func TestSpeedAndBadScreenH(t *testing.T) {
	cfg := winConfig()
	cfg.Speed = 2
	h := startCore(t, newFakePlat("windows", rect(0, 0, 2560, 1440)), cfg)
	h.connect()
	h.hello("darwin", proto.SideRight, 0) // bogus height: ratio falls back to 1
	h.peer.Send(proto.Message{Type: proto.TEnter, Frac: 0.5})
	h.waitState(StateControlled)
	h.peer.Send(proto.Message{Type: proto.TMouseMove, DX: 10, DY: 10})
	eventually(t, "move", func() bool { return h.plat.cur() == pt(21, 740) })
}

func TestTakeover(t *testing.T) {
	h := winReady(t, winConfig())
	h.peer.Send(proto.Message{Type: proto.TEnter, Frac: 0.5})
	h.waitState(StateControlled)
	h.peer.Send(proto.Message{Type: proto.TKey, HID: hidA, Down: true})
	eventually(t, "inject", func() bool { return len(h.plat.injected()) == 1 })

	// Jitter below the threshold does not take over.
	h.plat.move(500, 500, 1, 1)
	h.clk.Advance(150 * time.Millisecond)
	h.plat.move(500, 500, 1, 0)
	h.settle()
	h.expectNone()
	if h.core.State() != StateControlled {
		t.Fatal("jitter caused takeover")
	}
	// A real local movement does.
	h.plat.move(500, 500, 3, 2)
	m := h.expect(proto.TLeave)
	if m.Frac >= 0 {
		t.Errorf("takeover leave frac = %v, want < 0", m.Frac)
	}
	h.waitState(StateLocal)
	eventually(t, "released", func() bool { return h.plat.anyDown() == "" })
	// Physical input is never grabbed on the controlled side.
	if h.plat.isGrabbed() {
		t.Error("controlled side grabbed input")
	}

	// Key takeover.
	h.peer.Send(proto.Message{Type: proto.TEnter, Frac: 0.5})
	h.waitState(StateControlled)
	h.plat.key(hidB, true)
	if m := h.expect(proto.TLeave); m.Frac >= 0 {
		t.Errorf("frac = %v", m.Frac)
	}
	h.waitState(StateLocal)
	h.plat.key(hidB, false)

	// Button takeover.
	h.peer.Send(proto.Message{Type: proto.TEnter, Frac: 0.5})
	h.waitState(StateControlled)
	h.plat.button(platform.BtnRight, true)
	h.expect(proto.TLeave)
	h.waitState(StateLocal)
}

func TestTakeoverLeaveOnController(t *testing.T) {
	h := macReady(t)
	h.cross(491)
	h.peer.Send(proto.Message{Type: proto.TLeave, Frac: -1})
	h.waitState(StateLocal)
	if h.plat.isGrabbed() {
		t.Fatal("still grabbed")
	}
	if len(h.plat.warps) != 0 {
		t.Errorf("warped: %v", h.plat.warps)
	}
}

func pressHotkey(p *fakePlat) {
	p.key(hidLeftCtrl, true)
	p.key(hidLeftAlt, true)
	p.key(hidRightShift, true)
	p.key(hidEscape, true)
}

func releaseHotkey(p *fakePlat) {
	p.key(hidEscape, false)
	p.key(hidRightShift, false)
	p.key(hidLeftAlt, false)
	p.key(hidLeftCtrl, false)
}

func TestHotkeyWhileControlling(t *testing.T) {
	h := macReady(t)
	h.cross(491)
	pressHotkey(h.plat)
	// The modifiers were pressed during the grab and forwarded; Escape is not.
	for _, k := range []uint16{hidLeftCtrl, hidLeftAlt, hidRightShift} {
		if m := h.expect(proto.TKey); m.HID != k || !m.Down {
			t.Fatalf("got %+v want %#x down", m, k)
		}
	}
	// On the hotkey: ups for everything forwarded, then ReleaseAll.
	ups := map[uint16]bool{}
	for i := 0; i < 3; i++ {
		m := h.expect(proto.TKey)
		if m.Down || m.HID == hidEscape {
			t.Fatalf("got %+v", m)
		}
		ups[m.HID] = true
	}
	if len(ups) != 3 {
		t.Fatalf("ups = %v", ups)
	}
	h.expect(proto.TReleaseAll)
	// ... and Leave{-1}: the peer stops being controlled.
	if m := h.expect(proto.TLeave); m.Frac >= 0 {
		t.Errorf("hotkey leave frac = %v, want < 0", m.Frac)
	}
	h.waitState(StateLocal)
	if h.plat.isGrabbed() {
		t.Fatal("still grabbed")
	}
	if c := h.plat.cur(); c != pt(756, 491) {
		t.Errorf("cursor = %v, want screen centre", c)
	}
	releaseHotkey(h.plat)
	h.settle()
	h.expectNone() // no key-ups of the chord reach the peer
}

func TestHotkeyFromLocal(t *testing.T) {
	h := macReady(t)
	pressHotkey(h.plat)
	if m := h.expect(proto.TEnter); m.Frac != 0.5 {
		t.Errorf("hotkey enter frac = %v", m.Frac)
	}
	h.waitState(StateControlling)
	releaseHotkey(h.plat)
	h.settle()
	h.expectNone() // none of the chord's key events are forwarded

	// Typing works normally afterwards.
	h.plat.key(hidA, true)
	if m := h.expect(proto.TKey); m.HID != hidA {
		t.Fatalf("got %+v", m)
	}
	h.plat.key(hidA, false)
	h.expect(proto.TKey)

	// Toggle back with the hotkey. The chord's local OS key state is
	// repaired: the 4 ups released during the grab are injected locally.
	pressHotkey(h.plat)
	for i := 0; i < 3; i++ {
		h.expect(proto.TKey) // modifier downs (pressed during the grab)
	}
	for i := 0; i < 3; i++ {
		h.expect(proto.TKey) // their ups on exit
	}
	h.expect(proto.TReleaseAll)
	h.expect(proto.TLeave)
	h.waitState(StateLocal)
	eventually(t, "local chord ups", func() bool { return len(h.plat.injected()) == 4 })
	for _, k := range h.plat.injected() {
		if k.Down {
			t.Errorf("unexpected local down %+v", k)
		}
	}
	// Escape (non-modifier) is released before the modifiers.
	if k := h.plat.injected()[0]; k.HID != hidEscape {
		t.Errorf("first local up = %#x, want Escape", k.HID)
	}
	releaseHotkey(h.plat)
	h.settle()
	h.expectNone()
}

func TestCmdCtrlSwap(t *testing.T) {
	type tc struct {
		name           string
		myOS, peerOS   string
		swap           bool
		send, injected uint16
	}
	cases := []tc{
		{"win receives mac Cmd", "windows", "darwin", true, hidLeftGUI, hidLeftCtrl},
		{"win receives mac RCmd", "windows", "darwin", true, hidRightGUI, hidRightCtrl},
		{"mac receives win Ctrl", "darwin", "windows", true, hidLeftCtrl, hidLeftGUI},
		{"mac receives win RCtrl", "darwin", "windows", true, hidRightCtrl, hidRightGUI},
		{"alt untouched", "darwin", "windows", true, hidLeftAlt, hidLeftAlt},
		{"swap disabled", "windows", "darwin", false, hidLeftGUI, hidLeftGUI},
		{"both windows", "windows", "windows", true, hidLeftCtrl, hidLeftCtrl},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := winConfig()
			cfg.SwapCmdCtrl = c.swap
			h := startCore(t, newFakePlat(c.myOS, rect(0, 0, 1920, 1080)), cfg)
			h.connect()
			h.hello(c.peerOS, proto.SideRight, 1080)
			h.peer.Send(proto.Message{Type: proto.TEnter, Frac: 0.5})
			h.waitState(StateControlled)
			h.peer.Send(proto.Message{Type: proto.TKey, HID: c.send, Down: true})
			h.peer.Send(proto.Message{Type: proto.TKey, HID: hidC, Down: true})
			h.peer.Send(proto.Message{Type: proto.TKey, HID: hidC, Down: false})
			h.peer.Send(proto.Message{Type: proto.TKey, HID: c.send, Down: false})
			eventually(t, "4 injections", func() bool { return len(h.plat.injected()) == 4 })
			k := h.plat.injected()
			if k[0] != (injKey{c.injected, true}) || k[3] != (injKey{c.injected, false}) {
				t.Errorf("injected %+v, want %#x", k, c.injected)
			}
		})
	}
}

func TestReleaseAll(t *testing.T) {
	h := winReady(t, winConfig())
	h.peer.Send(proto.Message{Type: proto.TEnter, Frac: 0.5})
	h.waitState(StateControlled)
	h.peer.Send(proto.Message{Type: proto.TKey, HID: hidLeftShift, Down: true})
	h.peer.Send(proto.Message{Type: proto.TKey, HID: hidA, Down: true})
	h.peer.Send(proto.Message{Type: proto.TButton, Button: uint8(platform.BtnMiddle), Down: true})
	h.peer.Send(proto.Message{Type: proto.TButton, Button: 200, Down: true}) // invalid: ignored
	h.peer.Send(proto.Message{Type: proto.TReleaseAll})
	eventually(t, "released", func() bool {
		h.plat.mu.Lock()
		defer h.plat.mu.Unlock()
		return len(h.plat.btnLog) == 2 && len(h.plat.keys) == 4
	})
	if d := h.plat.anyDown(); d != "" {
		t.Errorf("still down: %s", d)
	}
	// Ups after ReleaseAll are not re-injected.
	h.peer.Send(proto.Message{Type: proto.TKey, HID: hidA, Down: false})
	h.settle()
	if n := len(h.plat.injected()); n != 4 {
		t.Errorf("extra injection: %+v", h.plat.injected())
	}
}

func TestNewSessionReplacesOld(t *testing.T) {
	h := macReady(t)
	h.plat.key(hidLeftShift, true)
	h.cross(491)
	old := h.peer
	oldMine := h.mine
	h.plat.key(hidLeftShift, false)
	h.settle()

	h.connect() // new session; core closes the old one first
	if !oldMine.isClosed() {
		t.Error("old session not closed")
	}
	_ = old
	h.waitState(StateLocal)
	if h.plat.isGrabbed() {
		t.Fatal("still grabbed after session replacement")
	}
	eventually(t, "local shift up", func() bool { return len(h.plat.injected()) == 1 })
	// The new session needs its own Hello before switching.
	h.clk.Advance(time.Second)
	h.plat.move(1400, 491, -5, 0)
	h.plat.move(1511, 491, 5, 0)
	h.settle()
	h.expectNone()
	h.hello("windows", proto.SideLeft, 1440)
	h.plat.move(1400, 491, -5, 0)
	h.plat.move(1511, 491, 5, 0)
	h.expect(proto.TEnter)
}

func TestSimultaneousEnter(t *testing.T) {
	h := macReady(t)
	h.cross(491)
	h.peer.Send(proto.Message{Type: proto.TEnter, Frac: 0.5})
	if m := h.expect(proto.TLeave); m.Frac >= 0 {
		t.Errorf("frac = %v", m.Frac)
	}
	if h.core.State() != StateControlling {
		t.Error("state changed")
	}
}

func TestShutdownReleases(t *testing.T) {
	// Controlled side: cancelling Run releases injected input.
	plat := newFakePlat("windows", rect(0, 0, 1920, 1080))
	h := startCore(t, plat, winConfig())
	h.connect()
	h.hello("darwin", proto.SideRight, 982)
	h.peer.Send(proto.Message{Type: proto.TEnter, Frac: 0.5})
	h.waitState(StateControlled)
	h.peer.Send(proto.Message{Type: proto.TKey, HID: hidA, Down: true})
	eventually(t, "inject", func() bool { return plat.anyDown() != "" })
	h.stop()
	if d := plat.anyDown(); d != "" {
		t.Errorf("still down after shutdown: %s", d)
	}
	if !h.mine.isClosed() {
		t.Error("session not closed on shutdown")
	}
}

func TestShutdownUngrabs(t *testing.T) {
	plat := newFakePlat("darwin", macMain)
	h := startCore(t, plat, macConfig())
	h.connect()
	h.hello("windows", proto.SideLeft, 1440)
	h.plat.key(hidA, true)
	h.cross(491)
	h.plat.key(hidA, false)
	h.settle()
	h.stop()
	if plat.isGrabbed() {
		t.Fatal("grabbed after shutdown")
	}
	if k := plat.injected(); len(k) != 1 || k[0] != (injKey{hidA, false}) {
		t.Errorf("local ups = %+v", k)
	}
	// Peer was told to release everything.
	saw := false
	for {
		m, ok := h.peer.recvTimeout(50 * time.Millisecond)
		if !ok {
			break
		}
		saw = saw || m.Type == proto.TReleaseAll
	}
	if !saw {
		t.Error("no ReleaseAll sent on shutdown")
	}
}

func TestClipboardSync(t *testing.T) {
	cfg := macConfig()
	cfg.ClipboardSync = true
	plat := newFakePlat("darwin", macMain)
	plat.clip = "hello\nworld"
	h := startCore(t, plat, cfg)
	h.connect()
	h.hello("windows", proto.SideLeft, 1440)

	// Leaving the Mac sends its clipboard after Enter.
	h.cross(491)
	if m := h.expect(proto.TClipboard); m.Text != "hello\nworld" {
		t.Fatalf("clipboard = %q", m.Text)
	}
	// Coming back: the peer (the side being left) sends its CRLF clipboard;
	// the Mac stores it with LF.
	h.peer.Send(proto.Message{Type: proto.TClipboard, Text: "from\r\nwindows"})
	h.peer.Send(proto.Message{Type: proto.TLeave, Frac: 0.5})
	h.waitState(StateLocal)
	eventually(t, "clipboard set", func() bool {
		plat.mu.Lock()
		defer plat.mu.Unlock()
		return plat.clip == "from\nwindows"
	})
	// Crossing again: the clipboard is what we received, so no echo.
	h.clk.Advance(time.Second)
	h.plat.move(1400, 491, -5, 0)
	h.cross(491)
	h.settle()
	time.Sleep(20 * time.Millisecond)
	h.settle()
	h.expectNone()
	// A local change is sent on the next crossing.
	h.peer.Send(proto.Message{Type: proto.TLeave, Frac: 0.5})
	h.waitState(StateLocal)
	plat.mu.Lock()
	plat.clip = "new text"
	plat.mu.Unlock()
	h.clk.Advance(time.Second)
	h.plat.move(1400, 491, -5, 0)
	h.cross(491)
	if m := h.expect(proto.TClipboard); m.Text != "new text" {
		t.Fatalf("clipboard = %q", m.Text)
	}
}

func TestClipboardNewlinesThroughManager(t *testing.T) {
	cases := []struct{ in, os, want string }{
		{"a\nb", "windows", "a\r\nb"},
		{"a\r\nb\nc", "windows", "a\r\nb\r\nc"},
		{"a\r\nb", "darwin", "a\nb"},
		{"a\nb", "darwin", "a\nb"},
		{"plain", "windows", "plain"},
	}
	for _, tc := range cases {
		t.Run(tc.os+tc.in, func(t *testing.T) {
			cfg := macConfig()
			cfg.ClipboardSync = true
			plat := newFakePlat(tc.os, macMain)
			h := startCore(t, plat, cfg)
			h.connect()
			h.hello("darwin", proto.SideLeft, 982)
			h.peer.Send(proto.Message{Type: proto.TClipboard, Text: tc.in})
			eventually(t, "normalized clipboard", func() bool {
				plat.mu.Lock()
				defer plat.mu.Unlock()
				return len(plat.clipWrites) != 0 && plat.clip == tc.want
			})
		})
	}
}

func TestHandlerNeverBlocks(t *testing.T) {
	// Without Run consuming, the handler must still return immediately,
	// keep events in order, merge motion only with the tail of the queue and
	// keep every key event while there is room.
	c := New(newFakePlat("darwin", macMain), macConfig())
	start := time.Now()
	c.handle(platform.Event{Type: platform.EvKey, HID: hidA, Down: true})
	for i := 0; i < queueSoftMax+5000; i++ {
		c.handle(platform.Event{Type: platform.EvMouseMove, X: 1, Y: 1, DX: 1})
	}
	c.handle(platform.Event{Type: platform.EvKey, HID: hidA, Down: false})
	c.handle(platform.Event{Type: platform.EvMouseMove, X: 2, Y: 2, DX: 1})
	c.handle(platform.Event{Type: platform.EvMouseMove, X: 3, Y: 3, DX: 1})
	if time.Since(start) > 2*time.Second {
		t.Fatal("handler blocked")
	}
	c.qMu.Lock()
	q := append([]platform.Event(nil), c.q...)
	c.qMu.Unlock()
	if n := len(q); n != queueSoftMax+2 {
		t.Fatalf("queue length = %d, want %d", n, queueSoftMax+2)
	}
	if q[0].Type != platform.EvKey || !q[0].Down {
		t.Errorf("first = %+v, want key down", q[0])
	}
	tail := q[queueSoftMax-1]
	if tail.Type != platform.EvMouseMove || tail.DX != 5002 {
		t.Errorf("merged move = %+v", tail)
	}
	if up := q[queueSoftMax]; up.Type != platform.EvKey || up.Down {
		t.Errorf("key up out of order: %+v", up)
	}
	// The moves after the key-up are merged with each other, never with the
	// moves before it.
	if last := q[queueSoftMax+1]; last.DX != 2 || last.X != 3 {
		t.Errorf("last = %+v", last)
	}
	total := 0.0
	for _, ev := range q {
		total += ev.DX
	}
	if total != queueSoftMax+5002 {
		t.Errorf("motion lost: total DX %v", total)
	}
	if c.Dropped() != 0 {
		t.Errorf("dropped = %d", c.Dropped())
	}
}

func TestQueueFullDropsAndReleases(t *testing.T) {
	// Fill the queue completely with non-mergeable events while the core is
	// stalled; it must count drops and, once it catches up, ungrab and tell
	// the peer to release everything.
	h := macReady(t)
	h.cross(491)
	gate := make(chan struct{})
	h.mine.gate.Store(&gate)
	h.plat.move(756, 491, 1, 0) // the core blocks sending this
	time.Sleep(20 * time.Millisecond)
	for i := 0; i < queueHardMax+10; i++ {
		h.plat.key(hidA, i%2 == 0)
	}
	if h.core.Dropped() == 0 {
		t.Fatal("expected drops when the queue is full")
	}
	done := h.collect()
	h.mine.gate.Store(nil)
	close(gate)
	h.waitState(StateLocal)
	if h.plat.isGrabbed() {
		t.Fatal("still grabbed after overflow")
	}
	h.waitLog("input queue overflowed")
	msgs := done()
	if n := len(msgs); n < 3 || msgs[n-2].Type != proto.TReleaseAll || msgs[n-1].Type != proto.TLeave || msgs[n-1].Frac >= 0 {
		t.Errorf("peer not told to release and stop being controlled; tail = %+v", msgs[max(0, n-3):])
	}
}

func TestQueueOverflowKeepsOrder(t *testing.T) {
	// Finding #12: with the core stalled on Send, a key-down followed by
	// thousands of moves and a key-up must reach the peer as down then up,
	// with no motion lost.
	for trial := 0; trial < 5; trial++ {
		h := macReady(t)
		h.cross(491)
		gate := make(chan struct{})
		h.mine.gate.Store(&gate)
		h.plat.move(756, 491, 1, 0) // the core blocks sending this
		time.Sleep(10 * time.Millisecond)
		for i := 0; i < queueSoftMax+100; i++ {
			h.plat.move(756, 491, 0, 1)
		}
		h.plat.key(hidA, true)
		for i := 0; i < 2000; i++ {
			h.plat.move(756, 491, 1, 0)
		}
		h.plat.key(hidA, false)
		done := h.collect()
		h.mine.gate.Store(nil)
		close(gate)
		h.settle()
		var keys []proto.Message
		var dy float64
		for _, m := range done() {
			switch m.Type {
			case proto.TKey:
				keys = append(keys, m)
			case proto.TMouseMove:
				dy += m.DY
			}
		}
		if len(keys) != 2 || !keys[0].Down || keys[1].Down {
			t.Fatalf("trial %d: key messages = %+v, want A down then up", trial, keys)
		}
		if dy != queueSoftMax+100 {
			t.Errorf("trial %d: forwarded DY = %v, want %d (motion lost)", trial, dy, queueSoftMax+100)
		}
		if h.core.State() != StateControlling {
			t.Fatalf("trial %d: state %s", trial, h.core.State())
		}
		h.stop()
	}
}
