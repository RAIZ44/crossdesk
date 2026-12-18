//go:build windows

package platform

import (
	"time"
	"unsafe"
)

// monitorLoop runs for the life of the capture (Start to Close). While
// grabbed it runs the hook watchdog (see winWatchdog) every
// winWatchdogTickMS, and at any time it refreshes the display cache (and,
// while grabbed, the park point) when the layout may have changed.
func (p *winPlatform) monitorLoop(stop <-chan struct{}) {
	tick := time.NewTicker(winWatchdogTickMS * time.Millisecond)
	defer tick.Stop()
	var wd winWatchdog
	for {
		select {
		case <-stop:
			return
		case <-p.refreshReq:
			p.refreshDisplays()
			// Coalesce bursts (the hook asks on every few off-park moves
			// while the park point is unreachable).
			select {
			case <-stop:
				return
			case <-time.After(100 * time.Millisecond):
			}
		case <-tick.C:
			if !p.grabbed.Load() {
				wd = winWatchdog{}
				if winGrabShown.Load() {
					p.hideStrayGrabWindow()
				}
				continue
			}
			li, ok := winLastInputTick()
			if !ok {
				continue
			}
			if wd.step(winTickCount(), li, p.lastHookTick.Load()) {
				p.watchdogTrip()
			}
		}
	}
}

// requestRefresh asks monitorLoop to re-read the display layout. Never
// blocks; safe on the hook thread.
func (p *winPlatform) requestRefresh() {
	select {
	case p.refreshReq <- struct{}{}:
	default:
	}
}

// refreshDisplays re-enumerates the displays and, while grabbed, moves the
// pin point to the center of the display now nearest to the requested park
// point (the old one may be gone). The hook re-pins on its next move.
func (p *winPlatform) refreshDisplays() {
	rects := p.refreshRects()
	p.grabMu.Lock()
	defer p.grabMu.Unlock()
	if !p.wantGrab.Load() {
		return
	}
	rx, ry := winUnpack(p.repPark.Load())
	ix, iy := winParkFor(rx, ry, rects)
	if p.intPark.Swap(winPack(ix, iy)) == winPack(ix, iy) {
		return
	}
	if w := winGrabWindow(); w != nil {
		w.post(func() { winGrabMove(w.hwnd, ix, iy) })
	}
}

// hideStrayGrabWindow is a safety net: the grab window takes the clicks
// under it, so it must never stay shown while not grabbed (e.g. if the
// window thread missed a request).
func (p *winPlatform) hideStrayGrabWindow() {
	p.grabMu.Lock() // SetGrab shows it before publishing wantGrab
	defer p.grabMu.Unlock()
	if !p.wantGrab.Load() {
		p.releaseForeground()
	}
}

// watchdogTrip ends a grab whose hooks have gone blind: it ungrabs, gives
// the foreground back, shows the cursors immediately, reinstalls the hooks
// and leaves ErrInputHookLost for the next SetGrab to report.
func (p *winPlatform) watchdogTrip() {
	p.grabMu.Lock()
	defer p.grabMu.Unlock()
	if !p.wantGrab.Load() {
		return
	}
	p.faultMu.Lock()
	p.fault = ErrInputHookLost
	p.faultMu.Unlock()
	p.wantGrab.Store(false)
	p.requestSync(p.wantSeq.Add(1))
	p.releaseForeground()
	_ = p.restoreCursorsNow()
	if tid := p.hookTid.Load(); tid != 0 {
		_, _, _ = procPostThreadMessageW.Call(uintptr(tid), winWMAppRehook, 0, 0)
	}
}

func winTickCount() uint32 {
	r, _, _ := procGetTickCount.Call()
	return uint32(r)
}

// winLastInputTick returns GetLastInputInfo's dwTime: the tick count of the
// session's most recent input event, whether or not our hooks saw it.
func winLastInputTick() (uint32, bool) {
	li := winLastInputInfo{cbSize: uint32(unsafe.Sizeof(winLastInputInfo{}))}
	if r, _, _ := procGetLastInputInfo.Call(uintptr(unsafe.Pointer(&li))); uint32(r) == 0 {
		return 0, false
	}
	return li.dwTime, true
}

// GrabLost implements GrabLossReporter: the watchdog ended the grab and the
// next SetGrab will report ErrInputHookLost.
func (p *winPlatform) GrabLost() bool {
	p.faultMu.Lock()
	defer p.faultMu.Unlock()
	return p.fault != nil
}
