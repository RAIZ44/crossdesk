//go:build windows

package platform

import (
	"runtime"
	"unsafe"
)

// hookLoop runs on its own locked OS thread for the life of the capture.
// Low-level hooks are bound to the installing thread and are only serviced
// while that thread waits in GetMessageW/PeekMessageW, so the hooks and the
// message loop must share this thread. The goroutine never unlocks: when it
// returns, the runtime terminates the OS thread along with its queue.
func (p *winPlatform) hookLoop(ready chan<- error, done chan<- struct{}) {
	runtime.LockOSThread()
	defer close(done)

	msg := &p.hookMsg
	// A thread has no message queue until it first calls a message function,
	// and PostThreadMessageW to a queue-less thread fails. Create it now so
	// SetGrab/Close can post to us as soon as hookTid is published.
	_, _, _ = procPeekMessageW.Call(uintptr(unsafe.Pointer(msg)), 0, winWMUser, winWMUser, winPMNoRemove)

	if err := p.installHooks(); err != nil {
		ready <- err
		return
	}
	p.lastHookTick.Store(winTickCount())
	p.hookTid.Store(winCurrentThreadID())
	ready <- nil

	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(msg)), 0, 0, 0)
		// BOOL result: 0 = WM_QUIT, -1 = error (bad arguments; would spin).
		if int32(uint32(r)) <= 0 {
			break
		}
		if msg.hwnd == 0 {
			switch msg.message {
			case winWMAppSyncGrab:
				p.syncGrab()
			case winWMAppRehook:
				// The watchdog found the hooks blind: Windows may have
				// removed one after a timeout. Reinstall both.
				p.unhookAll()
				if err := p.installHooks(); err != nil {
					p.faultMu.Lock()
					p.fault = err
					p.faultMu.Unlock()
				}
				p.lastHookTick.Store(winTickCount())
			}
		}
		// No windows live on this thread, so nothing needs dispatching.
	}
	p.hookTid.Store(0)
	p.unhookAll()
}

// installHooks installs both low-level hooks on the calling thread (the
// hook thread). hMod is the executable's module handle: some Windows
// versions reject global hooks with a NULL hMod (ERROR_HOOK_NEEDS_HMOD) even
// though the LL hook procedure is never injected into other processes.
func (p *winPlatform) installHooks() error {
	mh, _, err := procSetWindowsHookExW.Call(winWHMouseLL, winMouseCB, winHInstance, 0)
	if mh == 0 {
		return winCallErr("SetWindowsHookExW(WH_MOUSE_LL)", err)
	}
	kh, _, err := procSetWindowsHookExW.Call(winWHKeyboardLL, winKbdCB, winHInstance, 0)
	if kh == 0 {
		_, _, _ = procUnhookWindowsHookEx.Call(mh)
		return winCallErr("SetWindowsHookExW(WH_KEYBOARD_LL)", err)
	}
	p.mouseHook.Store(mh)
	p.kbdHook.Store(kh)
	return nil
}

func (p *winPlatform) unhookAll() {
	if h := p.mouseHook.Swap(0); h != 0 {
		_, _, _ = procUnhookWindowsHookEx.Call(h)
	}
	if h := p.kbdHook.Swap(0); h != 0 {
		_, _, _ = procUnhookWindowsHookEx.Call(h)
	}
}

// winCallNext passes a notification down the hook chain. On current Windows
// the hhk argument is ignored, but we pass ours for older systems.
func winCallNext(hhk, nCode, wParam, lParam uintptr) uintptr {
	r, _, _ := procCallNextHookEx.Call(hhk, nCode, wParam, lParam)
	return r
}

// The hook procedures have the LowLevelMouseProc / LowLevelKeyboardProc
// signature LRESULT CALLBACK(int nCode, WPARAM, LPARAM). nCode is declared
// uintptr rather than int: it is a 32-bit C int, and on 64-bit Windows the
// upper half of its register is not guaranteed to be zero/sign-extended, so
// it is truncated to int32 before use and passed through unchanged to
// CallNextHookEx.
//
// Rules followed here: nCode < 0 (anything but HC_ACTION) must go straight
// to CallNextHookEx; returning nonzero for HC_ACTION swallows the event; the
// procedure must be fast (Windows silently unhooks procedures that exceed
// LowLevelHooksTimeout, ~300ms-1s); and a panic must never unwind into
// Windows, so it is recovered and the event passed on.

func winMouseProc(nCode, wParam, lParam uintptr) (ret uintptr) {
	p := winActive.Load()
	if int32(uint32(nCode)) != winHCAction || p == nil || lParam == 0 {
		var hhk uintptr
		if p != nil {
			hhk = p.mouseHook.Load()
		}
		return winCallNext(hhk, nCode, wParam, lParam)
	}
	defer func() {
		if recover() != nil {
			ret = winCallNext(p.mouseHook.Load(), nCode, wParam, lParam)
		}
	}()
	p.lastHookTick.Store(winTickCount())
	if p.onMouse(uint32(wParam), winPtr[winMSLLHookStruct](lParam)) {
		return 1
	}
	return winCallNext(p.mouseHook.Load(), nCode, wParam, lParam)
}

func winKbdProc(nCode, wParam, lParam uintptr) (ret uintptr) {
	p := winActive.Load()
	if int32(uint32(nCode)) != winHCAction || p == nil || lParam == 0 {
		var hhk uintptr
		if p != nil {
			hhk = p.kbdHook.Load()
		}
		return winCallNext(hhk, nCode, wParam, lParam)
	}
	defer func() {
		if recover() != nil {
			ret = winCallNext(p.kbdHook.Load(), nCode, wParam, lParam)
		}
	}()
	p.lastHookTick.Store(winTickCount())
	if p.onKey(winPtr[winKBDLLHookStruct](lParam)) {
		return 1
	}
	return winCallNext(p.kbdHook.Load(), nCode, wParam, lParam)
}

// onMouse handles one mouse notification on the hook thread and reports
// whether to suppress it. Allocation-free.
func (p *winPlatform) onMouse(msg uint32, s *winMSLLHookStruct) bool {
	x, y := s.pt.x, s.pt.y
	// Warp origins are consumed by the first mouse notification of any kind
	// after the warp: the system calls the hook for one event at a time, so
	// only the event already waiting for the hook when the warp happened can
	// carry a pre-warp point (see winGrabTrack).
	warps := p.takeWarps()
	if msg != winWMMouseMove {
		warps = nil
	}
	if s.flags&winLLMHFInjected != 0 && s.dwExtraInfo == winInjectMagic {
		// Our own SendInput (MoveCursor etc.): never reported, never
		// suppressed, but it moves the cursor, so track it as the baseline
		// for the next physical delta.
		if msg == winWMMouseMove {
			cx, cy := winClamp(x, y, p.cachedRects())
			p.last.Store(winPack(cx, cy))
		}
		return false
	}
	injected := s.flags&(winLLMHFInjected|winLLMHFLowerILInjected) != 0
	if !injected {
		switch msg {
		case winWMLButtonDown:
			winRecordPhysicalLeft(&p.physicalLeft, &p.physicalLeftEpoch, true)
		case winWMLButtonUp:
			winRecordPhysicalLeft(&p.physicalLeft, &p.physicalLeftEpoch, false)
		}
	}
	grabbed := p.grabbed.Load()

	if grabbed {
		g := winGrabView{on: true}
		g.repX, g.repY = winUnpack(p.repPark.Load())
		if msg == winWMMouseMove {
			if ep := p.grabEpoch.Load(); p.track.epoch != ep {
				p.track = winGrabTrack{epoch: ep}
			}
			px, py := winUnpack(p.intPark.Load())
			cur, curOK := p.hookCursorPos()
			base, repin, refresh := p.track.move(winXY{x, y}, cur, curOK, winXY{px, py}, warps)
			if repin {
				// Pinned from inside the callback: the system computes the
				// next move only after we return, so it starts from park.
				_, _, _ = procSetCursorPos.Call(uintptr(px), uintptr(py))
			}
			if refresh {
				p.requestRefresh()
			}
			g.baseX, g.baseY = base.x, base.y
		}
		ev, deliver, _, _ := winMouseToEvent(msg, x, y, s.mouseData, injected, g, 0, 0, p.cachedRects())
		if deliver {
			p.handler(ev)
		}
		// While grabbed every physical mouse event is swallowed: the cursor
		// does not move and no application sees clicks or wheel.
		return true
	}

	lx, ly := winUnpack(p.last.Load())
	if len(warps) > 0 {
		if cur, ok := p.hookCursorPos(); ok {
			if base, stale := winUngrabbedStale(winXY{x, y}, cur, warps); stale {
				// Computed from where the cursor was before a warp (e.g. the
				// park point, just before an ungrab): passing it on would
				// move the cursor back there. Report its motion, keep the
				// cursor where the warp put it.
				p.last.Store(winPack(cur.x, cur.y))
				if dx, dy := x-base.x, y-base.y; dx != 0 || dy != 0 {
					p.handler(Event{Type: EvMouseMove, X: float64(cur.x), Y: float64(cur.y),
						DX: float64(dx), DY: float64(dy)})
				}
				return true
			}
			lx, ly = cur.x, cur.y
		}
	}
	ev, deliver, nx, ny := winMouseToEvent(msg, x, y, s.mouseData, injected, winGrabView{}, lx, ly, p.cachedRects())
	if msg == winWMMouseMove {
		p.last.Store(winPack(nx, ny))
	}
	if deliver {
		p.handler(ev)
	}
	return false
}

// hookCursorPos (hook thread) returns GetCursorPos. Inside a low-level
// mouse hook that is the position BEFORE the move being reported.
func (p *winPlatform) hookCursorPos() (winXY, bool) {
	r, _, _ := procGetCursorPos.Call(uintptr(unsafe.Pointer(&p.hookPt)))
	if uint32(r) == 0 {
		return winXY{}, false
	}
	return winXY{p.hookPt.x, p.hookPt.y}, true
}

// onKey handles one keyboard notification on the hook thread and reports
// whether to suppress it. Allocation-free.
//
// Repeats: the LL hook sees typematic auto-repeat as further key-downs with
// no repeat flag; they are delivered with Repeat set (see winKeyRepeat).
func (p *winPlatform) onKey(s *winKBDLLHookStruct) bool {
	if s.flags&winLLKHFInjected != 0 && s.dwExtraInfo == winInjectMagic {
		return false // our own SendInput
	}
	grabbed := p.grabbed.Load()
	if ev, ok := winKeyToEvent(s.vkCode, s.scanCode, s.flags); ok {
		vk := s.vkCode & 0xFF
		var wasDown bool
		if grabbed {
			// Suppressed keys never reach the async key state, so keep our
			// own, seeded per key from the async state (which is still
			// accurate for a key's first event of this grab).
			if ep := p.grabEpoch.Load(); p.keyEpoch[vk] != ep {
				p.keyEpoch[vk] = ep
				p.keyHeld[vk] = winAsyncKeyDown(vk)
			}
			wasDown = p.keyHeld[vk]
			p.keyHeld[vk] = ev.Down
		} else {
			// Called before the system processes the event, so this is
			// the state before this key-down.
			wasDown = winAsyncKeyDown(vk)
		}
		if ev.Down {
			ev.Repeat = winKeyRepeat(wasDown, vk, p.lastDownVK, s.time, p.lastDownTime, p.haveLastDown)
			p.lastDownVK, p.lastDownTime, p.haveLastDown = vk, s.time, true
		}
		if int(ev.HID) < len(p.hidVK) {
			p.hidVK[ev.HID].Store(vk)
		}
		p.handler(ev)
	}
	// Ctrl+Alt+Del and Win+L are handled below the hook level and cannot be
	// suppressed; everything else is while grabbed.
	return grabbed
}
