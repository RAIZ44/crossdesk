package core

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/RAIZ44/crossdesk/internal/platform"
	"github.com/RAIZ44/crossdesk/internal/proto"
)

const (
	hidL      = 0x0F
	hidDelete = 0x4C
)

// enterWin makes the Windows harness Controlled at frac 0.5 (cursor (1,720))
// and moves the virtual cursor inward so the leave hysteresis is satisfied.
func (h *harness) enterWin() {
	h.t.Helper()
	h.peer.Send(proto.Message{Type: proto.TEnter, Frac: 0.5})
	h.waitState(StateControlled)
	h.peer.Send(proto.Message{Type: proto.TMouseMove, DX: 300})
	h.settle()
}

// #9: the hotkey pressed on the controlled machine takes it back and stays
// there; it never sends that machine's input to the peer.
func TestHotkeyOnControlledMachineTakesOver(t *testing.T) {
	h := winReady(t, winConfig())
	h.peer.Send(proto.Message{Type: proto.TEnter, Frac: 0.5})
	h.waitState(StateControlled)
	pressHotkey(h.plat)
	if m := h.expect(proto.TLeave); m.Frac >= 0 {
		t.Fatalf("leave frac = %v, want takeover", m.Frac)
	}
	h.settle()
	h.expectNone() // in particular no Enter
	if h.core.State() != StateLocal || h.plat.isGrabbed() {
		t.Fatalf("state %s grabbed=%v, want local and not grabbed", h.core.State(), h.plat.isGrabbed())
	}
	h.waitLog("took this machine back")
	releaseHotkey(h.plat)
	h.settle()
	h.expectNone()

	// A later, deliberate hotkey on this (now local) machine does switch.
	pressHotkey(h.plat)
	h.expect(proto.TEnter)
	h.waitState(StateControlling)
}

// #18: a modifier whose up the hook never saw cannot complete the hotkey.
func TestStaleModifierCannotFireHotkey(t *testing.T) {
	h := winReady(t, winConfig())
	// Ctrl+Alt+Del: the ups happen on the secure desktop, unseen.
	h.plat.key(hidLeftCtrl, true)
	h.plat.key(hidLeftAlt, true)
	h.plat.key(hidDelete, true)
	h.plat.forgetKey(hidLeftCtrl)
	h.plat.forgetKey(hidLeftAlt)
	h.plat.forgetKey(hidDelete)
	// Later: Ctrl+Shift+Esc (Task Manager).
	h.plat.key(hidLeftCtrl, false)
	h.plat.key(hidLeftCtrl, true)
	h.plat.key(hidLeftShift, true)
	h.plat.key(hidEscape, true)
	h.settle()
	h.expectNone()
	if h.core.State() != StateLocal || h.plat.isGrabbed() {
		t.Fatal("a stale Alt fired the hotkey")
	}
	// The real chord still works.
	h.plat.key(hidEscape, false)
	h.plat.key(hidLeftAlt, true)
	h.plat.key(hidEscape, true)
	h.expect(proto.TEnter)
}

// #18: a key whose up was missed is not swallowed as "autorepeat" later.
func TestMissedKeyUpIsAFreshPress(t *testing.T) {
	h := macReady(t)
	// Lock-screen style: GUI and L go down, their ups are never seen.
	h.plat.key(hidLeftGUI, true)
	h.plat.key(hidL, true)
	h.plat.forgetKey(hidLeftGUI)
	h.plat.forgetKey(hidL)
	h.cross(491) // the resync drops both, so no stale GUI is forwarded
	h.plat.key(hidL, true)
	if m := h.expect(proto.TKey); m.HID != hidL || !m.Down {
		t.Fatalf("got %+v, want L down", m)
	}
	h.plat.key(hidL, false)
	if m := h.expect(proto.TKey); m.HID != hidL || m.Down {
		t.Fatalf("got %+v, want L up", m)
	}
	h.plat.key(hidLeftGUI, true)
	if m := h.expect(proto.TKey); m.HID != hidLeftGUI || !m.Down {
		t.Fatalf("got %+v, want GUI down", m)
	}
	// While grabbed, a second non-repeat down of a forwarded key means its
	// up was missed: the old press is completed first.
	h.plat.key(hidA, true)
	h.expect(proto.TKey)
	h.plat.key(hidA, true)
	if m := h.expect(proto.TKey); m.HID != hidA || m.Down {
		t.Fatalf("got %+v, want A up before the fresh down", m)
	}
	if m := h.expect(proto.TKey); m.HID != hidA || !m.Down {
		t.Fatalf("got %+v, want A down", m)
	}
}

// Contract (a)/(c): forwarded auto-repeats are injected as downs.
func TestRemoteAutoRepeatInjected(t *testing.T) {
	h := winReady(t, winConfig())
	h.enterWin()
	for _, down := range []bool{true, true, true, false} {
		h.peer.Send(proto.Message{Type: proto.TKey, HID: hidA, Down: down})
	}
	eventually(t, "injections", func() bool { return len(h.plat.injected()) == 4 })
	want := []injKey{{hidA, true}, {hidA, true}, {hidA, true}, {hidA, false}}
	for i, k := range h.plat.injected() {
		if k != want[i] {
			t.Fatalf("injected %+v, want %+v", h.plat.injected(), want)
		}
	}
}

// #10: never leave the controlled side while an injected button is held.
func TestNoLeaveDuringDrag(t *testing.T) {
	h := winReady(t, winConfig())
	h.enterWin()
	h.peer.Send(proto.Message{Type: proto.TButton, Button: uint8(platform.BtnLeft), Down: true})
	h.peer.Send(proto.Message{Type: proto.TMouseMove, DX: -1000})
	h.settle()
	h.expectNone()
	if h.core.State() != StateControlled {
		t.Fatal("left in the middle of a drag")
	}
	if c := h.plat.cur(); c.X != 0 {
		t.Errorf("cursor = %v, want clamped at the edge", c)
	}
	h.plat.mu.Lock()
	log := strings.Join(h.plat.btnLog, " ")
	h.plat.mu.Unlock()
	if log != "btn(1,true)" {
		t.Errorf("buttons = %s", log)
	}
	// Released: the next push leaves.
	h.peer.Send(proto.Message{Type: proto.TButton, Button: uint8(platform.BtnLeft), Down: false})
	h.peer.Send(proto.Message{Type: proto.TMouseMove, DX: -10})
	h.expect(proto.TLeave)
	h.waitState(StateLocal)
}

// #15: reverse jitter right after entering does not bounce the cursor back.
func TestLeaveHysteresis(t *testing.T) {
	h := winReady(t, winConfig())
	h.peer.Send(proto.Message{Type: proto.TEnter, Frac: 0.5})
	h.waitState(StateControlled)
	h.peer.Send(proto.Message{Type: proto.TMouseMove, DX: -1})
	h.peer.Send(proto.Message{Type: proto.TMouseMove, DX: -1})
	h.settle()
	h.expectNone()
	if h.core.State() != StateControlled {
		t.Fatal("bounced back on jitter")
	}
	// After the guard time a push out leaves.
	h.clk.Advance(leaveGuardTime)
	h.peer.Send(proto.Message{Type: proto.TMouseMove, DX: -1})
	h.expect(proto.TLeave)
	h.waitState(StateLocal)

	// Moving far enough inward also re-enables leaving, without waiting.
	h.peer.Send(proto.Message{Type: proto.TEnter, Frac: 0.5})
	h.waitState(StateControlled)
	h.peer.Send(proto.Message{Type: proto.TMouseMove, DX: 4}) // ~5.9 units: not yet
	h.peer.Send(proto.Message{Type: proto.TMouseMove, DX: -10})
	h.settle()
	h.expectNone()
	h.peer.Send(proto.Message{Type: proto.TMouseMove, DX: 10}) // ~14.7 units in
	h.peer.Send(proto.Message{Type: proto.TMouseMove, DX: -100})
	h.expect(proto.TLeave)
}

// #15: after a bounce the controller re-arms although the user keeps
// pushing against the edge.
func TestControllerRearmsWhilePushing(t *testing.T) {
	h := macReady(t)
	h.cross(491)
	h.peer.Send(proto.Message{Type: proto.TLeave, Frac: 0.5})
	h.waitState(StateLocal)
	for i := 0; i < 5; i++ {
		h.plat.move(1511, 491, 3, 0)
		h.settle()
		h.clk.Advance(20 * time.Millisecond)
	}
	h.settle()
	h.expectNone() // within the cooldown
	h.clk.Advance(rearmCooldown)
	h.plat.move(1511, 491, 3, 0)
	h.expect(proto.TEnter)
}

// #11: interior step edges never switch, with motion either way.
func TestStepEdgeDoesNotCross(t *testing.T) {
	plat := newFakePlat("darwin", macMain, rect(1512, 0, 1920, 600))
	h := startCore(t, plat, macConfig())
	h.connect()
	h.hello("windows", proto.SideLeft, 1440)
	plat.move(1511, 590, 0, 5)
	plat.move(1511, 610, 0, 20) // straight down along the step: "arrived"?
	plat.move(1511, 700, 5, 0)  // pushing right into the step
	plat.move(1511, 900, 9, 0)
	h.settle()
	h.expectNone()
	if h.core.State() != StateLocal {
		t.Fatal("crossed at an interior step")
	}
	plat.move(3431, 300, 5, 0)
	if m := h.expect(proto.TEnter); math.Abs(m.Frac-300.0/982) > 1e-9 {
		t.Errorf("frac = %v", m.Frac)
	}
}

func TestStepEdgeDoesNotCrossWindows(t *testing.T) {
	plat := newFakePlat("windows", rect(0, 0, 2560, 1440), rect(2560, 0, 1920, 1080))
	cfg := winConfig()
	cfg.PeerSide = proto.SideRight
	h := startCore(t, plat, cfg)
	h.connect()
	h.hello("darwin", proto.SideLeft, 982)
	plat.move(2559, 1300, 5, 0)
	plat.move(2500, 1300, 0, 0)
	plat.move(2559, 1300, 0, 0)
	h.settle()
	h.expectNone()
	plat.move(4479, 500, 5, 0)
	h.expect(proto.TEnter)
}

// A failed manager write preserves local content. Only a successful write
// marks the clipboard sequence as synced.
func TestClipboardWriteFailureKeepsLocalClipboard(t *testing.T) {
	cfg := winConfig()
	cfg.ClipboardSync = true
	plat := newFakePlat("windows", rect(0, 0, 2560, 1440))
	plat.clip = "old"
	plat.clipErr = errors.New("OpenClipboard: access denied")
	h := startCore(t, plat, cfg)
	h.connect()
	h.hello("darwin", proto.SideRight, 982)
	h.peer.Send(proto.Message{Type: proto.TClipboard, Text: "new from mac"})
	h.enterWin()
	h.waitLog("access denied")
	h.peer.Send(proto.Message{Type: proto.TMouseMove, DX: -99999})
	h.expect(proto.TLeave)
	h.waitState(StateLocal)
	time.Sleep(20 * time.Millisecond)
	h.settle()
	if m := h.expect(proto.TClipboard); m.Text != "old" {
		t.Fatalf("clipboard after failed write = %q", m.Text)
	}
}

// #13: if the OS alters the text on write, reading it back is not an echo.
func TestClipboardAlteredOnWriteNoEcho(t *testing.T) {
	cfg := winConfig()
	cfg.ClipboardSync = true
	plat := newFakePlat("windows", rect(0, 0, 2560, 1440))
	plat.clipXf = func(s string) string { return strings.ReplaceAll(s, "\x00", "") }
	h := startCore(t, plat, cfg)
	h.connect()
	h.hello("darwin", proto.SideRight, 982)
	h.peer.Send(proto.Message{Type: proto.TClipboard, Text: "a\x00b"})
	h.enterWin()
	eventually(t, "clipboard written", func() bool {
		plat.mu.Lock()
		defer plat.mu.Unlock()
		return plat.clip == "ab"
	})
	h.peer.Send(proto.Message{Type: proto.TMouseMove, DX: -99999})
	h.expect(proto.TLeave)
	time.Sleep(20 * time.Millisecond)
	h.settle()
	h.expectNone()
}

// #14: Leave{-1} from the controller makes the controlled side go Local and
// sync its clipboard back.
func TestControllerWithdrawReleasesAndSyncsClipboard(t *testing.T) {
	cfg := winConfig()
	cfg.ClipboardSync = true
	plat := newFakePlat("windows", rect(0, 0, 2560, 1440))
	h := startCore(t, plat, cfg)
	h.connect()
	h.hello("darwin", proto.SideRight, 982)
	h.enterWin()
	h.peer.Send(proto.Message{Type: proto.TKey, HID: hidLeftGUI, Down: true})
	eventually(t, "inject", func() bool { return plat.anyDown() != "" })
	plat.mu.Lock()
	plat.clip = "copied on windows"
	plat.mu.Unlock()
	h.peer.Send(proto.Message{Type: proto.TReleaseAll})
	h.peer.Send(proto.Message{Type: proto.TLeave, Frac: -1})
	h.waitState(StateLocal)
	if d := plat.anyDown(); d != "" {
		t.Errorf("still down: %s", d)
	}
	if m := h.expect(proto.TClipboard); m.Text != "copied on windows" {
		t.Errorf("clipboard = %q", m.Text)
	}
}

// #14 end to end: the hotkey on the controller ends the session on both
// sides and the clipboard copied on the peer follows the user back.
func TestTwoCoresHotkeyExit(t *testing.T) {
	macPlat := newFakePlat("darwin", macMain)
	winPlat := newFakePlat("windows", rect(0, 0, 2560, 1440))
	macCfg, winCfg := macConfig(), winConfig()
	macCfg.ClipboardSync, winCfg.ClipboardSync = true, true
	mac := startCore(t, macPlat, macCfg)
	win := startCore(t, winPlat, winCfg)
	macEnd, winEnd := newPipe("mac", "win")
	mac.sess <- macEnd
	win.sess <- winEnd
	eventually(t, "both hellos", func() bool { return mac.core.readyA.Load() && win.core.readyA.Load() })
	macPlat.move(1511, 491, 5, 0)
	win.waitState(StateControlled)
	winPlat.mu.Lock()
	winPlat.clip = "copied on windows"
	winPlat.mu.Unlock()
	pressHotkey(macPlat)
	mac.waitState(StateLocal)
	win.waitState(StateLocal)
	eventually(t, "clipboard on mac", func() bool {
		macPlat.mu.Lock()
		defer macPlat.mu.Unlock()
		return macPlat.clip == "copied on windows"
	})
	releaseHotkey(macPlat)
	if d := winPlat.anyDown(); d != "" {
		t.Errorf("windows stuck: %s", d)
	}
}

// #17: a grab failure (e.g. Secure Event Input) keeps us Local, sends no
// Enter and is logged once.
func TestGrabFailureStaysLocal(t *testing.T) {
	h := macReady(t)
	h.plat.mu.Lock()
	h.plat.grabErr = errors.New("secure event input is on")
	h.plat.mu.Unlock()
	for i := 0; i < 3; i++ {
		h.plat.move(1400, 491, -5, 0)
		h.settle()
		h.clk.Advance(time.Second)
		h.plat.move(1511, 491, 5, 0)
		h.settle()
	}
	h.settle()
	h.expectNone()
	if h.core.State() != StateLocal || h.plat.isGrabbed() {
		t.Fatal("not local after grab failure")
	}
	h.waitLog("secure event input is on")
	time.Sleep(20 * time.Millisecond)
	if n := h.logContains("secure event input is on"); n != 1 {
		t.Errorf("grab error logged %d times, want 1", n)
	}
	h.plat.mu.Lock()
	h.plat.grabErr = nil
	h.plat.mu.Unlock()
	h.plat.move(1400, 491, -5, 0)
	h.settle()
	h.clk.Advance(time.Second)
	h.plat.move(1511, 491, 5, 0)
	h.expect(proto.TEnter)
}

// A named platform error gets the "not switching" wording.
func TestGrabFailureNamedError(t *testing.T) {
	h := macReady(t)
	h.plat.mu.Lock()
	h.plat.grabErr = fmt.Errorf("%w (held by loginwindow, pid 1)", platform.ErrSecureInput)
	h.plat.mu.Unlock()
	h.plat.move(1511, 491, 5, 0)
	h.settle()
	h.expectNone()
	h.waitLog("not switching to the peer")
}

// Secure input switched on while grabbed: give the input back.
func TestSecureInputWhileGrabbedReturnsLocal(t *testing.T) {
	h := macReady(t)
	h.cross(491)
	h.plat.mu.Lock()
	h.plat.secure = true
	h.plat.mu.Unlock()
	h.expect(proto.TReleaseAll) // within a poll interval
	if m := h.expect(proto.TLeave); m.Frac >= 0 {
		t.Errorf("leave frac = %v", m.Frac)
	}
	h.waitState(StateLocal)
	if h.plat.isGrabbed() {
		t.Fatal("still grabbed")
	}
}

// #17: a Logf that blocks forever never stalls the core.
func TestBlockingLogfNeverStallsCore(t *testing.T) {
	block := make(chan struct{})
	cfg := macConfig()
	cfg.Logf = func(string, ...any) { <-block }
	h := startCore(t, newFakePlat("darwin", macMain), cfg)
	t.Cleanup(func() { close(block) }) // runs before h.stop
	h.connect()
	h.hello("windows", proto.SideLeft, 1440)
	h.cross(491)
	h.plat.move(756, 491, 3, 0)
	h.expect(proto.TMouseMove)
	pressHotkey(h.plat)
	for i := 0; i < 6; i++ {
		h.expect(proto.TKey)
	}
	h.expect(proto.TReleaseAll)
	h.expect(proto.TLeave)
	h.waitState(StateLocal)
	if h.plat.isGrabbed() {
		t.Fatal("still grabbed")
	}
}

// #22: my display change is announced with a repeated Hello, and a repeated
// Hello from the peer updates the motion scale.
func TestDisplayChangeResendsHello(t *testing.T) {
	h := macReady(t)
	h.plat.setDisplays(rect(0, 0, 1728, 1117))
	h.clk.Advance(displayRefresh)
	h.plat.move(500, 500, 1, 0)
	if m := h.expect(proto.THello); m.ScreenH != 1117 {
		t.Errorf("hello ScreenH = %v", m.ScreenH)
	}
	// No change: no more Hellos.
	h.clk.Advance(displayRefresh)
	h.plat.move(500, 501, 0, 1)
	h.settle()
	h.expectNone()
}

func TestPeerHelloUpdatesScale(t *testing.T) {
	h := winReady(t, winConfig()) // peer ScreenH 982
	h.peer.Send(proto.Message{Type: proto.THello, Version: proto.Version, Name: "peer", OS: "darwin", PeerSide: proto.SideRight, ScreenH: 1440})
	h.settle()
	h.peer.Send(proto.Message{Type: proto.TEnter, Frac: 0.5})
	h.waitState(StateControlled)
	h.peer.Send(proto.Message{Type: proto.TMouseMove, DX: 100})
	eventually(t, "move", func() bool { return h.plat.cur() == pt(101, 720) })
}

func TestScrollSpeed(t *testing.T) {
	if DefaultConfig().ScrollSpeed != 1 {
		t.Fatal("default ScrollSpeed must be 1")
	}
	cfg := winConfig()
	cfg.ScrollSpeed = 2.5
	h := winReady(t, cfg)
	h.enterWin()
	h.peer.Send(proto.Message{Type: proto.TScroll, DX: -12, DY: 120})
	eventually(t, "scroll", func() bool {
		h.plat.mu.Lock()
		defer h.plat.mu.Unlock()
		return len(h.plat.scrolls) == 1
	})
	if s := h.plat.scrolls[0]; s != [2]float64{-30, 300} {
		t.Errorf("scroll = %v", s)
	}
	// Zero means 1.
	if c := New(newFakePlat("windows"), Config{}); c.cfg.ScrollSpeed != 1 {
		t.Errorf("zero ScrollSpeed -> %v", c.cfg.ScrollSpeed)
	}
}

// #23: the clipboard always follows Enter and the held modifiers.
func TestClipboardFollowsEnter(t *testing.T) {
	cfg := macConfig()
	cfg.ClipboardSync = true
	plat := newFakePlat("darwin", macMain)
	plat.clip = "x"
	h := startCore(t, plat, cfg)
	h.connect()
	h.hello("windows", proto.SideLeft, 1440)
	h.plat.key(hidLeftShift, true)
	h.cross(491) // asserts Enter is the first message
	if m := h.expect(proto.TKey); m.HID != hidLeftShift || !m.Down {
		t.Fatalf("got %+v", m)
	}
	h.expect(proto.TClipboard)
}
