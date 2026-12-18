//go:build windows

package platform

import (
	"errors"
	"fmt"
	"math"
	"time"
	"unsafe"

	"github.com/RAIZ44/crossdesk/internal/keymap"
)

// errWinInjectBlocked is returned when SendInput inserts fewer events than
// requested. Preallocated: while an elevated window has focus every injected
// move fails, and the error path should not allocate.
var errWinInjectBlocked = errors.New("platform: SendInput was blocked " +
	"(an elevated window or the secure desktop has focus; see WindowsUIPIHint)")

// sendInputLocked submits p.inbuf[:n]. Caller holds injMu. Every event
// carries winInjectMagic in dwExtraInfo so our hooks can skip it.
func (p *winPlatform) sendInputLocked(n int) error {
	for i := 0; i < n; i++ {
		// dwExtraInfo sits at different offsets in MOUSEINPUT and KEYBDINPUT,
		// so it must be written through the member matching the type.
		in := &p.inbuf[i]
		if in.typ == winInputKeyboard {
			in.ki().dwExtraInfo = winInjectMagic
		} else {
			in.mi.dwExtraInfo = winInjectMagic
		}
	}
	r, _, _ := procSendInput.Call(uintptr(n), uintptr(unsafe.Pointer(&p.inbuf[0])), unsafe.Sizeof(winInput{}))
	// SendInput returns the number of events inserted. When UIPI blocks it,
	// neither the result nor GetLastError identifies the cause.
	if int(uint32(r)) != n {
		return errWinInjectBlocked
	}
	return nil
}

// MoveCursor injects an absolute move normalized over the whole virtual
// desktop (MOUSEEVENTF_VIRTUALDESK). Absolute injected moves are not subject
// to pointer acceleration, so the cursor lands exactly on the pixel.
func (p *winPlatform) MoveCursor(pt Point) error {
	x, y, ok := winRoundPoint(pt)
	if !ok {
		return errWinBadPoint
	}
	vx, vy, vw, vh := winVirtualScreen()
	if vw <= 0 || vh <= 0 {
		// GetSystemMetrics reports 0 on failure; fall back to the bounding
		// box of the known displays.
		rs := p.cachedRects()
		if len(rs) == 0 {
			return errors.New("platform: virtual screen size unavailable")
		}
		b := rs[0]
		for _, r := range rs[1:] {
			b.minX, b.minY = min(b.minX, r.minX), min(b.minY, r.minY)
			b.maxX, b.maxY = max(b.maxX, r.maxX), max(b.maxY, r.maxY)
		}
		vx, vy, vw, vh = b.minX, b.minY, b.maxX-b.minX, b.maxY-b.minY
	}
	p.injMu.Lock()
	defer p.injMu.Unlock()
	p.inbuf[0] = winInput{typ: winInputMouse, mi: winMouseInput{
		dx:      winNormAbs(x, vx, vw),
		dy:      winNormAbs(y, vy, vh),
		dwFlags: winMouseEventFMove | winMouseEventFAbsolute | winMouseEventFVirtualDesk,
	}}
	if err := p.sendInputLocked(1); err != nil {
		return err
	}
	// The hook also records our move when it sees it; storing it now keeps
	// the baseline right even before that notification arrives.
	cx, cy := winClamp(x, y, p.cachedRects())
	p.last.Store(winPack(cx, cy))
	return nil
}

// InjectButton presses or releases a button at the current cursor position
// (no MOUSEEVENTF_MOVE). X buttons carry XBUTTON1/XBUTTON2 in mouseData.
func (p *winPlatform) InjectButton(b Button, down bool) error {
	flags, data, ok := winButtonInput(b, down)
	if !ok {
		return fmt.Errorf("platform: unknown mouse button %d", b)
	}
	p.injMu.Lock()
	defer p.injMu.Unlock()
	p.inbuf[0] = winInput{typ: winInputMouse, mi: winMouseInput{mouseData: data, dwFlags: flags}}
	if err := p.sendInputLocked(1); err != nil {
		return err
	}
	p.btnDown[b] = down
	return nil
}

// InjectScroll injects wheel motion in WHEEL_DELTA units (120 = one notch;
// positive dy = up, positive dx = right, which matches MOUSEEVENTF_WHEEL /
// MOUSEEVENTF_HWHEEL directly). Fractions accumulate across calls; Windows
// accepts any integer amount (smooth-scrolling apps handle sub-notch values).
func (p *winPlatform) InjectScroll(dx, dy float64) error {
	if math.IsNaN(dx) || math.IsInf(dx, 0) || math.IsNaN(dy) || math.IsInf(dy, 0) {
		return errors.New("platform: non-finite scroll amount")
	}
	p.injMu.Lock()
	defer p.injMu.Unlock()
	n := 0
	if v := winWheelStep(&p.accY, dy); v != 0 {
		// mouseData is a DWORD holding a signed amount.
		p.inbuf[n] = winInput{typ: winInputMouse, mi: winMouseInput{mouseData: uint32(v), dwFlags: winMouseEventFWheel}}
		n++
	}
	if v := winWheelStep(&p.accX, dx); v != 0 {
		p.inbuf[n] = winInput{typ: winInputMouse, mi: winMouseInput{mouseData: uint32(v), dwFlags: winMouseEventFHWheel}}
		n++
	}
	if n == 0 {
		return nil
	}
	return p.sendInputLocked(n)
}

// InjectKey injects a key edge, by scancode or (for the keys keymap marks)
// by virtual key; see winKeyInputFor.
func (p *winPlatform) InjectKey(hid uint16, down bool) error {
	vk, scan, flags, ok := winKeyInputFor(hid, down)
	if !ok {
		return fmt.Errorf("platform: HID usage %#04x has no Windows key", hid)
	}
	p.injMu.Lock()
	defer p.injMu.Unlock()
	return p.injectKeyLocked(hid, vk, scan, flags, down)
}

// A down for a key already injected down is an auto-repeat: Windows does not
// auto-repeat injected keys, so the sender forwards its repeats and each one
// is simply another key-down here, exactly like a keyboard's typematic.
func (p *winPlatform) injectKeyLocked(hid, vk, scan uint16, flags uint32, down bool) error {
	if down && !winIsCtrlHID(hid) && (p.keysDown[keymap.LeftCtrl] || p.keysDown[keymap.RightCtrl]) {
		// Possibly Ctrl+C / Ctrl+Break into a console (ours included): let
		// the console handler know it came from us. Recorded before the
		// injection, which is what generates the console event.
		p.lastCtrlKey.Store(time.Now().UnixNano())
	}
	p.inbuf[0] = winInput{typ: winInputKeyboard}
	k := p.inbuf[0].ki()
	k.wVk, k.wScan, k.dwFlags = vk, scan, flags
	if err := p.sendInputLocked(1); err != nil {
		return err
	}
	if int(hid) < len(p.keysDown) {
		p.keysDown[hid] = down
	}
	return nil
}

// releaseInjected sends key-up / button-up for everything we injected down
// and never released, so nothing stays stuck after Close. Best effort.
func (p *winPlatform) releaseInjected() {
	p.injMu.Lock()
	defer p.injMu.Unlock()
	for hid, down := range p.keysDown {
		if !down {
			continue
		}
		p.keysDown[hid] = false
		if vk, scan, flags, ok := winKeyInputFor(uint16(hid), false); ok {
			_ = p.injectKeyLocked(uint16(hid), vk, scan, flags, false)
		}
	}
	for b, down := range p.btnDown {
		if !down {
			continue
		}
		p.btnDown[b] = false
		if flags, data, ok := winButtonInput(Button(b), false); ok {
			p.inbuf[0] = winInput{typ: winInputMouse, mi: winMouseInput{mouseData: data, dwFlags: flags}}
			_ = p.sendInputLocked(1)
		}
	}
	p.accX, p.accY = 0, 0
}
