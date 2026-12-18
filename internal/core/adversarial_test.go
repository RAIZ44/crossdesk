package core

import (
	"errors"
	"testing"
	"time"

	"github.com/RAIZ44/crossdesk/internal/platform"
	"github.com/RAIZ44/crossdesk/internal/proto"
	"github.com/RAIZ44/crossdesk/internal/share"
)

func isolatedCore(t *testing.T, p platform.Platform) *Core {
	t.Helper()
	c := New(p, DefaultConfig())
	c.mgr = share.New(nil, share.Config{Root: t.TempDir()})
	c.myOS = p.OS()
	c.displays = []platform.Rect{macMain}
	t.Cleanup(c.mgr.Close)
	return c
}

func TestHeldDropTimeoutBeforeAndAfterReady(t *testing.T) {
	for _, ready := range []bool{false, true} {
		t.Run(map[bool]string{false: "no stream", true: "stalled stream"}[ready], func(t *testing.T) {
			p := newFakePlat("darwin", macMain)
			c := isolatedCore(t, p)
			clock := newFakeClock()
			c.now = clock.Now
			c.state = StateControlled
			c.drag = dragState{id: 99, ready: ready}
			if ready {
				c.injBtns[platform.BtnLeft] = true
				_ = p.InjectButton(platform.BtnLeft, true)
			}
			c.onRemoteButton(platform.BtnLeft, false)
			clock.Advance(dragDropTimeout - time.Millisecond)
			c.pollDragTimeout()
			if c.state != StateControlled || !c.drag.dropPending {
				t.Fatal("drop expired before deadline")
			}
			// Duplicate ups must not extend the frozen-cursor deadline.
			c.onRemoteButton(platform.BtnLeft, false)
			clock.Advance(time.Millisecond)
			c.pollDragTimeout()
			if c.state != StateLocal || c.drag.id != 0 || p.anyDown() != "" {
				t.Fatal("timeout left a drag or injected button active")
			}
		})
	}
}

func TestSourceEscapeReleasesWithoutPeerResponse(t *testing.T) {
	p := newFakePlat("darwin", macMain)
	c := isolatedCore(t, p)
	c.state = StateControlling
	c.drag = dragState{id: 42, source: true}
	c.fwdBtns[platform.BtnLeft] = true
	_ = p.SetGrab(true, platform.Point{})
	c.onKey(platform.Event{Type: platform.EvKey, HID: hidEscape, Down: true})
	if c.state != StateLocal || c.drag.id != 0 || p.isGrabbed() || p.anyDown() != "" {
		t.Fatal("Escape required a peer response to restore local input")
	}
}

type failingReleasePlatform struct {
	*fakePlat
	ungrabs, buttons, keys int
}

func (p *failingReleasePlatform) SetGrab(on bool, point platform.Point) error {
	if !on && p.ungrabs > 0 {
		p.ungrabs--
		return errors.New("temporary ungrab failure")
	}
	return p.fakePlat.SetGrab(on, point)
}

func (p *failingReleasePlatform) InjectButton(button platform.Button, down bool) error {
	if !down && p.buttons > 0 {
		p.buttons--
		return errors.New("temporary button release failure")
	}
	return p.fakePlat.InjectButton(button, down)
}

func (p *failingReleasePlatform) InjectKey(key uint16, down bool) error {
	if !down && p.keys > 0 {
		p.keys--
		return errors.New("temporary key release failure")
	}
	return p.fakePlat.InjectKey(key, down)
}

func TestReleaseFailuresRetriedWhileLocal(t *testing.T) {
	p := &failingReleasePlatform{fakePlat: newFakePlat("darwin", macMain), ungrabs: 1, buttons: 1, keys: 1}
	c := isolatedCore(t, p)
	c.state = StateControlling
	_ = p.SetGrab(true, platform.Point{})
	c.exitControlling(nil, false, "test")
	if !c.ungrabPending || !p.isGrabbed() {
		t.Fatal("failed ungrab was not retained for retry")
	}
	c.injBtns[platform.BtnLeft] = true
	c.injKeys[hidLeftCtrl] = struct{}{}
	_ = p.InjectButton(platform.BtnLeft, true)
	_ = p.InjectKey(hidLeftCtrl, true)
	c.releaseInjected()
	if !c.injBtns[platform.BtnLeft] || !c.injKeys.has(hidLeftCtrl) {
		t.Fatal("failed releases lost their tracked state")
	}
	c.poll()
	if c.ungrabPending || p.isGrabbed() || p.anyDown() != "" || c.injBtns.any() || len(c.injKeys) != 0 {
		t.Fatal("poll did not retry failed releases")
	}
}

func TestRemoteReleaseFailureAndLocalUpsRetried(t *testing.T) {
	p := &failingReleasePlatform{fakePlat: newFakePlat("darwin", macMain), buttons: 2, keys: 2}
	c := isolatedCore(t, p)
	c.state = StateControlled
	c.onRemoteKey(hidLeftCtrl, true)
	c.onRemoteKey(hidLeftCtrl, false)
	if c.state != StateLocal || !c.injKeys.has(hidLeftCtrl) {
		t.Fatal("failed remote key-up discarded its release state")
	}
	c.state = StateControlled
	c.onRemoteButton(platform.BtnLeft, true)
	c.onRemoteButton(platform.BtnLeft, false)
	if c.state != StateLocal || !c.injBtns[platform.BtnLeft] {
		t.Fatal("failed remote button-up discarded its release state")
	}
	c.localUps[hidLeftShift] = struct{}{}
	c.localBtnUps[platform.BtnRight] = true
	_ = p.InjectKey(hidLeftShift, true)
	_ = p.InjectButton(platform.BtnRight, true)
	c.poll()
	if p.anyDown() != "" || len(c.localUps) != 0 || c.localBtnUps.any() {
		t.Fatal("poll did not finish remote and local releases")
	}
}

type endedDragPlatform struct{ *fakePlat }

func (*endedDragPlatform) DragEnded() bool { return true }

func TestOSDragEndAndLateCompletion(t *testing.T) {
	p := &endedDragPlatform{newFakePlat("darwin", macMain)}
	c := isolatedCore(t, p)
	c.state = StateControlled
	c.drag = dragState{id: 8, ready: true}
	c.injBtns[platform.BtnLeft] = true
	_ = p.InjectButton(platform.BtnLeft, true)
	c.pollDragTimeout()
	c.onDragEvent(share.Event{Kind: share.DragDone, ID: 8})
	c.onDragEvent(share.Event{Kind: share.DragReady, ID: 8, Paths: []string{"late"}})
	if c.state != StateLocal || c.drag.id != 0 || p.anyDown() != "" {
		t.Fatal("ended OS drag or late events left input active")
	}
}

func TestNewSessionClearsDragProbe(t *testing.T) {
	h := macReady(t)
	h.plat.button(platform.BtnLeft, true)
	h.plat.move(1511, 491, 1, 0)
	h.settle()
	// The old press exhausted its polling window. A new session must not
	// inherit that deadline or a pending drag ID from the previous session.
	h.clk.Advance(2 * time.Second)
	mine, peer := newPipe("new local", "new peer")
	defer peer.Close()
	h.sess <- mine
	if _, ok := peer.recvTimeout(time.Second); !ok {
		t.Fatal("new session did not send Hello")
	}
	if err := peer.Send(proto.Message{Type: proto.THello, Version: proto.Version, OS: "windows", PeerSide: proto.SideLeft, ScreenH: 982}); err != nil {
		t.Fatal(err)
	}
	h.plat.mu.Lock()
	h.plat.dragPaths = []string{testFile(t, "new-session.txt", []byte("data"))}
	h.plat.mu.Unlock()
	h.plat.move(1511, 491, 1, 0)
	h.waitState(StateControlling)
}

func TestFailedReleaseAllOrReentryReturnsLocal(t *testing.T) {
	for _, action := range []string{"ReleaseAll", "Enter"} {
		t.Run(action, func(t *testing.T) {
			p := &failingReleasePlatform{fakePlat: newFakePlat("darwin", macMain), keys: 2}
			c := isolatedCore(t, p)
			mine, peer := newPipe("local", "peer")
			defer peer.Close()
			c.sess = mine
			c.state, c.peerHello, c.side = StateControlled, true, proto.SideRight
			c.onRemoteKey(hidLeftCtrl, true)
			if action == "ReleaseAll" {
				c.onNet(netMsg{m: proto.Message{Type: proto.TReleaseAll}})
			} else {
				c.onEnter(0.5)
			}
			if c.state != StateLocal {
				t.Fatal("release failure left the peer driving stuck input")
			}
			c.poll()
			c.poll()
			if p.anyDown() != "" {
				t.Fatal("failed release was never retried")
			}
		})
	}
}
