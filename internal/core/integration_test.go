package core

import (
	"math"
	"testing"
	"time"

	"github.com/RAIZ44/crossdesk/internal/platform"
	"github.com/RAIZ44/crossdesk/internal/proto"
)

// TestTwoCores wires a darwin Core and a windows Core through an in-memory
// session pair and performs a full crossing and return, checking frac
// continuity, motion scaling, Cmd->Ctrl swap, button forwarding, clipboard
// sync and that nothing is left stuck on either side.
func TestTwoCores(t *testing.T) {
	macPlat := newFakePlat("darwin", macMain)
	macPlat.clip = "copied on mac\n"
	winPlat := newFakePlat("windows", rect(0, 0, 2560, 1440))

	macCfg := macConfig()
	macCfg.ClipboardSync = true
	winCfg := winConfig()
	winCfg.PeerSide = proto.SideNone // learn it from the Mac's Hello
	winCfg.ClipboardSync = true

	mac := startCore(t, macPlat, macCfg)
	win := startCore(t, winPlat, winCfg)
	macEnd, winEnd := newPipe("mac", "win")
	mac.sess <- macEnd
	win.sess <- winEnd
	eventually(t, "both hellos", func() bool { return mac.core.readyA.Load() && win.core.readyA.Load() })

	// Cross at 30% of the Mac's height.
	y := 0.3 * 982
	macPlat.move(1511, y, 6, 0)
	mac.waitState(StateControlling)
	win.waitState(StateControlled)
	if !macPlat.isGrabbed() || winPlat.isGrabbed() {
		t.Fatal("grab state wrong")
	}
	entry := winPlat.cur()
	if entry.X != 1 || math.Abs(entry.Y-0.3*1440) > 1e-6 {
		t.Fatalf("windows entry = %v", entry)
	}
	// Clipboard followed the user to Windows, with CRLF.
	eventually(t, "clipboard on windows", func() bool {
		winPlat.mu.Lock()
		defer winPlat.mu.Unlock()
		return winPlat.clip == "copied on mac\r\n"
	})

	// Mac motion drives the Windows cursor, scaled by 1440/982.
	macPlat.move(756, 491, 100, 50)
	scale := 1440.0 / 982
	want := pt(1+100*scale, entry.Y+50*scale)
	eventually(t, "windows cursor moved", func() bool {
		c := winPlat.cur()
		return math.Abs(c.X-want.X) < 1e-3 && math.Abs(c.Y-want.Y) < 1e-3
	})

	// Cmd+C on the Mac keyboard arrives as Ctrl+C on Windows.
	macPlat.key(hidLeftGUI, true)
	macPlat.key(hidC, true)
	macPlat.key(hidC, false)
	macPlat.key(hidLeftGUI, false)
	eventually(t, "keys on windows", func() bool { return len(winPlat.injected()) == 4 })
	got := winPlat.injected()
	wantKeys := []injKey{{hidLeftCtrl, true}, {hidC, true}, {hidC, false}, {hidLeftCtrl, false}}
	for i := range wantKeys {
		if got[i] != wantKeys[i] {
			t.Fatalf("windows injected %+v, want %+v", got, wantKeys)
		}
	}
	if n := len(macPlat.injected()); n != 0 {
		t.Fatalf("mac injected locally while controlling: %+v", macPlat.injected())
	}

	// A click.
	macPlat.button(platform.BtnLeft, true)
	macPlat.button(platform.BtnLeft, false)
	eventually(t, "click on windows", func() bool {
		winPlat.mu.Lock()
		defer winPlat.mu.Unlock()
		return len(winPlat.btnLog) == 2
	})

	// Hold Shift on the Mac while going back: it must not stick on Windows.
	macPlat.key(hidLeftShift, true)
	eventually(t, "shift on windows", func() bool { return len(winPlat.injected()) == 5 })

	// Copy something on Windows; it should follow the user back to the Mac.
	winPlat.mu.Lock()
	winPlat.clip = "from windows\r\nline 2"
	winPlat.mu.Unlock()

	// Move back left, straight out of Windows' left edge (dy = 0).
	macPlat.move(756, 491, -400, 0)
	mac.waitState(StateLocal)
	win.waitState(StateLocal)
	if macPlat.isGrabbed() {
		t.Fatal("mac still grabbed")
	}
	// Frac continuity: the Mac cursor returns at the height it left Windows.
	wantY := want.Y / 1440 * 982
	if c := macPlat.cur(); c.X != 1510 || math.Abs(c.Y-wantY) > 1e-6 {
		t.Errorf("mac return = %v, want (1510,%v)", c, wantY)
	}
	eventually(t, "shift released on windows", func() bool { return winPlat.anyDown() == "" })
	eventually(t, "clipboard on mac", func() bool {
		macPlat.mu.Lock()
		defer macPlat.mu.Unlock()
		return macPlat.clip == "from windows\nline 2"
	})
	macPlat.key(hidLeftShift, false)

	// The Mac does not bounce straight back, and nothing echoes.
	macPlat.move(1511, wantY, 3, 0)
	mac.settle()
	win.settle()
	if mac.core.State() != StateLocal || win.core.State() != StateLocal {
		t.Fatal("bounced back")
	}

	// Cross again after the cooldown; the Windows clipboard is not echoed
	// back to Windows (the Mac's clipboard equals what it received).
	mac.clk.Advance(time.Second)
	macPlat.move(1400, 600, -5, 0)
	macPlat.move(1511, 600, 5, 0)
	win.waitState(StateControlled)
	mac.settle()
	time.Sleep(20 * time.Millisecond)
	win.settle()
	winPlat.mu.Lock()
	sets := len(winPlat.clipSets)
	winPlat.mu.Unlock()
	if sets != 1 {
		t.Errorf("windows clipboard written %d times, want 1 (no echo)", sets)
	}

	// The Windows user grabs their own mouse: takeover.
	winPlat.move(1000, 1000, 10, 0)
	mac.waitState(StateLocal)
	win.waitState(StateLocal)
	if macPlat.isGrabbed() {
		t.Fatal("mac still grabbed after takeover")
	}

	// Drop the link while the Mac is controlling: it ungrabs.
	mac.clk.Advance(time.Second)
	macPlat.move(1400, 600, -5, 0)
	macPlat.move(1511, 600, 5, 0)
	win.waitState(StateControlled)
	macEnd.kill()
	mac.waitState(StateLocal)
	win.waitState(StateLocal)
	if macPlat.isGrabbed() {
		t.Fatal("mac grabbed after link loss")
	}
	if d := winPlat.anyDown(); d != "" {
		t.Errorf("windows stuck: %s", d)
	}
	if d := macPlat.anyDown(); d != "" {
		t.Errorf("mac stuck: %s", d)
	}
}
