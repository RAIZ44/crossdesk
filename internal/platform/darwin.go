//go:build darwin

package platform

/*
#cgo CFLAGS: -Wall
#cgo LDFLAGS: -framework CoreGraphics -framework ApplicationServices -framework CoreFoundation -framework AppKit -framework Foundation -framework IOKit -framework Carbon
#include <stdlib.h>
#include "darwin_bridge.h"
#include "darwin_share.h"
*/
import "C"

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/RAIZ44/crossdesk/internal/keymap"
)

// Setting CROSSDESK_NO_PROMPT=1 stops Start from asking macOS to show its
// permission dialogs (useful for automated runs); the checks still happen.
const noPromptEnv = "CROSSDESK_NO_PROMPT"

var (
	errClosed       = errors.New("platform: closed")
	errStarted      = errors.New("platform: already started")
	errNilHandler   = errors.New("platform: nil handler")
	errOtherActive  = errors.New("platform: another macOS capture instance is already running in this process")
	errNotFinite    = errors.New("platform: non-finite coordinate")
	errEventCreate  = errors.New("platform: CoreGraphics could not create the event")
	errNoDisplays   = errors.New("platform: no active displays")
	errCursor       = errors.New("platform: could not read cursor position")
	errClipboardSet = errors.New("platform: could not write the clipboard")
)

// activePlatform is the instance whose handler receives tap callbacks. The
// exported callback cannot carry a Go pointer through C, so there is at most
// one capturing instance per process (the tap itself is process-global too).
var activePlatform atomic.Pointer[darwinPlatform]

type darwinPlatform struct {
	mu      sync.Mutex
	src     unsafe.Pointer // CGEventSourceRef for injection; nil after Close
	started bool
	closed  bool
	grabbed bool
	tapDone chan struct{}

	// handler is written before the tap goroutine starts and only read by
	// the tap thread afterwards.
	handler Handler
	tr      translator // tap thread only

	// Injection state, guarded by mu.
	inj        injKeyState
	injButtons heldButtons
	clicks     clickTracker
	scroll     scrollAccum

	// Drag requests are serialized independently of injection: AppKit may
	// run a tracking loop while the core continues moving and releasing.
	dragMu      sync.Mutex
	dragRequest unsafe.Pointer // retained Objective-C request; guarded by dragMu
	dragPress   atomic.Pointer[darwinDragSnapshot]
}

// New returns the macOS platform. It does not need any permission; Start
// checks Accessibility / Input Monitoring.
func New() (Platform, error) {
	src := C.ms_source_create()
	if src == nil {
		return nil, errors.New("platform: CGEventSourceCreate failed")
	}
	return &darwinPlatform{src: src}, nil
}

func (p *darwinPlatform) OS() string { return "darwin" }

func (p *darwinPlatform) Displays() ([]Rect, error) {
	var buf [32 * 4]C.double
	n := int(C.ms_displays(&buf[0], 32))
	if n < 0 {
		return nil, errors.New("platform: CGGetActiveDisplayList failed")
	}
	if n == 0 {
		return nil, errNoDisplays
	}
	rs := make([]Rect, 0, n)
	for i := 0; i < n; i++ {
		r := Rect{
			MinX: float64(buf[i*4+0]),
			MinY: float64(buf[i*4+1]),
			MaxX: float64(buf[i*4+2]),
			MaxY: float64(buf[i*4+3]),
		}
		if r.W() > 0 && r.H() > 0 {
			rs = append(rs, r)
		}
	}
	rs = dedupeRects(rs)
	if len(rs) == 0 {
		return nil, errNoDisplays
	}
	return rs, nil
}

func (p *darwinPlatform) CursorPos() (Point, error) {
	var x, y C.double
	if C.ms_cursor_pos(&x, &y) != 0 {
		return Point{}, errCursor
	}
	return Point{float64(x), float64(y)}, nil
}

// permissionError explains which privacy permissions are missing.
func permissionError(ax, listen, post bool) error {
	state := func(ok bool) string {
		if ok {
			return "granted"
		}
		return "NOT granted"
	}
	return fmt.Errorf(`platform: macOS refused to create the input event tap (missing permissions).
Crossdesk needs both of these in System Settings > Privacy & Security:
  - Accessibility     (capture + inject input): %s
  - Input Monitoring  (read keyboard/mouse):    %s
  (event posting reported: %s)
Enable the app that launches crossdesk there (your terminal app such as Terminal
or iTerm, or the crossdesk binary itself), then quit and relaunch it. If you
rebuilt the binary, remove the old entry and add it again: macOS ties the grant
to the exact executable. "go run" builds a new temporary binary each time, so
use a fixed path from "go build" instead`, state(ax), state(listen), state(post))
}

func (p *darwinPlatform) Start(h Handler) error {
	if h == nil {
		return errNilHandler
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return errClosed
	}
	if p.started {
		return errStarted
	}
	if !activePlatform.CompareAndSwap(nil, p) {
		return errOtherActive
	}

	prompt := C.int(1)
	if v := os.Getenv(noPromptEnv); v != "" && v != "0" {
		prompt = 0
	}
	ax := C.ms_ax_trusted(prompt) != 0
	listen := C.ms_listen_access(prompt) != 0
	post := C.ms_post_access(0) != 0

	p.handler = h
	p.tr.mods.reset(uint64(C.ms_current_flags()))
	p.tapDone = make(chan struct{})
	ready := make(chan bool, 1)
	go p.tapLoop(ready)
	if !<-ready {
		<-p.tapDone
		activePlatform.CompareAndSwap(p, nil)
		return permissionError(ax, listen, post)
	}
	p.started = true
	if !ax || !listen {
		// The tap exists but macOS may still filter keyboard events or drop
		// our injected events; say so rather than failing silently.
		fmt.Fprintf(os.Stderr, "platform: warning: event tap created but permissions look incomplete (Accessibility: %v, Input Monitoring: %v); keyboard capture or injection may not work\n", ax, listen)
	}
	return nil
}

// tapLoop owns the event tap. CFRunLoops are per OS thread, so the goroutine
// stays locked to its thread for its whole life; it deliberately never
// unlocks, which makes the Go runtime retire the thread (and its run loop
// state) when the goroutine exits.
func (p *darwinPlatform) tapLoop(ready chan<- bool) {
	runtime.LockOSThread()
	defer close(p.tapDone)
	if C.ms_tap_create() != 0 {
		ready <- false
		return
	}
	ready <- true
	C.ms_tap_run()
}

// msGoTapEvent is called by the C tap callback on the tap thread for every
// physical event of interest. It must be fast: only a left down may wait
// briefly (at most 5ms) for its main-thread drag-pasteboard baseline.
//
//export msGoTapEvent
func msGoTapEvent(ev *C.msEvent) {
	p := activePlatform.Load()
	if p == nil || ev == nil || p.handler == nil {
		return
	}
	// A panic escaping into C would take the whole process down with the
	// mouse possibly grabbed; contain it and keep the tap alive.
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "platform: panic in input handler: %v\n", r)
		}
	}()
	if ev.kind == C.MS_EV_BUTTON && ev.button == 0 {
		p.observeDragButton(ev.down != 0)
	}
	r := rawEvent{
		kind:          int32(ev.kind),
		button:        int32(ev.button),
		down:          ev.down != 0,
		keycode:       uint16(ev.keycode),
		autorepeat:    ev.autorepeat != 0,
		continuous:    ev.continuous != 0,
		flags:         uint64(ev.flags),
		x:             float64(ev.x),
		grabbed:       ev.grabbed != 0,
		capsRestore:   ev.caps_restore >= 0,
		capsRestoreOn: ev.caps_restore == 1,
		subtype:       int32(ev.subtype),
		data1:         int64(ev.data1),
		y:             float64(ev.y),
		dx:            float64(ev.dx),
		dy:            float64(ev.dy),
		line1:         float64(ev.line1),
		line2:         float64(ev.line2),
		point1:        float64(ev.point1),
		point2:        float64(ev.point2),
		frac1:         float64(ev.frac1),
		frac2:         float64(ev.frac2),
	}
	p.tr.translate(&r, p.handler)
}

func (p *darwinPlatform) SetGrab(on bool, park Point) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !on {
		// Unconditionally: ms_set_grab(0) always leaves the mouse
		// associated and the cursor shown (balanced), so a call here can
		// only ever repair the local mouse, never break it.
		C.ms_set_grab(0, 0, 0)
		p.grabbed = false
		return nil
	}
	if p.closed {
		return errClosed
	}
	if !finite(park.X, park.Y) {
		return errNotFinite
	}
	// Under Secure Event Input (a focused password field, Terminal's Secure
	// Keyboard Entry, ...) macOS does not deliver keyboard events to event
	// taps: they could neither be suppressed nor forwarded and would land in
	// the focused Mac field instead. Refuse to grab.
	if !p.grabbed {
		if err := secureInputError(); err != nil {
			return err
		}
	}
	// Repeated grabs just move the park point (idempotent otherwise).
	C.ms_set_grab(1, C.double(park.X), C.double(park.Y))
	p.grabbed = true
	return nil
}

// secureInputError returns an error wrapping ErrSecureInput when Secure
// Event Input is enabled, naming the process that holds it when known.
func secureInputError() error {
	if C.ms_secure_input() == 0 {
		return nil
	}
	var name [256]C.char
	pid := int(C.ms_secure_input_pid(&name[0], C.int(len(name))))
	switch n := C.GoString(&name[0]); {
	case pid > 0 && n != "":
		return fmt.Errorf("%w (held by %s, pid %d)", ErrSecureInput, n, pid)
	case pid > 0:
		return fmt.Errorf("%w (held by pid %d)", ErrSecureInput, pid)
	}
	return ErrSecureInput
}

// SecureInputEnabled implements SecureInputReporter: it reports whether
// macOS Secure Event Input is on right now (keyboard capture is then blind).
func (p *darwinPlatform) SecureInputEnabled() bool {
	return C.ms_secure_input() != 0
}

// IsKeyDown reports the HID system's view of the physical key. Caps Lock is
// reported to the handler as an instantaneous tap and media keys cannot be
// queried, so both always report false.
func (p *darwinPlatform) IsKeyDown(hid uint16) bool {
	if hid == keymap.KeyCapsLock || isMediaHID(hid) {
		return false
	}
	kc, ok := keymap.HIDToMac(hid)
	if !ok {
		return false
	}
	return C.ms_key_state(C.int(kc)) != 0
}

func (p *darwinPlatform) WarpCursor(pt Point) error {
	if !finite(pt.X, pt.Y) {
		return errNotFinite
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return errClosed
	}
	// While grabbed this also moves the park point (see ms_warp).
	C.ms_warp(C.double(pt.X), C.double(pt.Y))
	return nil
}

func (p *darwinPlatform) MoveCursor(pt Point) error {
	if !finite(pt.X, pt.Y) {
		return errNotFinite
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.src == nil {
		return errClosed
	}
	typ, btn := p.injButtons.moveType()
	flags := p.inj.flags()
	if C.ms_post_mouse(p.src, C.int(typ), C.int(btn), C.double(pt.X), C.double(pt.Y), 0, C.uint64_t(flags)) != 0 {
		return errEventCreate
	}
	return nil
}

func (p *darwinPlatform) InjectButton(b Button, down bool) error {
	typ, btn, ok := buttonEventType(b, down)
	if !ok {
		return fmt.Errorf("platform: unknown button %d", b)
	}
	pos, err := p.CursorPos()
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.src == nil {
		return errClosed
	}
	var clicks int64
	if down {
		interval := time.Duration(float64(C.ms_double_click_interval()) * float64(time.Second))
		if interval <= 0 || interval > 5*time.Second {
			interval = 500 * time.Millisecond
		}
		clicks = p.clicks.down(b, pos, time.Now(), interval)
	} else {
		clicks = p.clicks.up(b)
	}
	return p.postButtonLocked(typ, btn, down, pos, clicks)
}

func (p *darwinPlatform) postButtonLocked(typ, btn int, down bool, pos Point, clicks int64) error {
	flags := p.inj.flags()
	if C.ms_post_mouse(p.src, C.int(typ), C.int(btn), C.double(pos.X), C.double(pos.Y), C.int64_t(clicks), C.uint64_t(flags)) != 0 {
		return errEventCreate
	}
	p.injButtons.set(btn, down)
	return nil
}

func (p *darwinPlatform) InjectScroll(dx, dy float64) error {
	if !finite(dx, dy) {
		return errNotFinite
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.src == nil {
		return errClosed
	}
	out := p.scroll.add(dx, dy)
	flags := C.uint64_t(p.inj.flags())
	if out.lineV != 0 || out.lineH != 0 {
		if C.ms_post_scroll(p.src, C.MS_SCROLL_LINE, C.int32_t(out.lineV), C.int32_t(out.lineH), flags) != 0 {
			return errEventCreate
		}
	}
	if out.pxV != 0 || out.pxH != 0 {
		if C.ms_post_scroll(p.src, C.MS_SCROLL_PIXEL, C.int32_t(out.pxV), C.int32_t(out.pxH), flags) != 0 {
			return errEventCreate
		}
	}
	return nil // anything below one pixel is carried to the next call
}

func (p *darwinPlatform) InjectKey(hid uint16, down bool) error {
	kc, ok := keymap.HIDToMac(hid)
	if !ok {
		return fmt.Errorf("platform: HID usage 0x%02X has no macOS key", hid)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.src == nil {
		return errClosed
	}
	before := p.inj
	plan := p.inj.key(hid, down)
	switch {
	case plan.skip:
		return nil
	case plan.media:
		// Volume / mute as the NSEventTypeSystemDefined events real media
		// keys produce; a keyDown with the legacy kVK_Volume* keycodes does
		// nothing on current macOS.
		if C.ms_post_media(C.int(plan.nx), cbool(down), cbool(plan.repeat)) != 0 {
			p.inj = before
			return errEventCreate
		}
		return nil
	}
	flags := p.inj.flags() | keyExtraFlags(kc)
	if C.ms_post_key(p.src, C.int(kc), cbool(down), cbool(plan.flagsChanged), cbool(plan.repeat), C.uint64_t(flags)) != 0 {
		p.inj = before
		return errEventCreate
	}
	return nil
}

func cbool(b bool) C.int {
	if b {
		return 1
	}
	return 0
}

// releaseInjectedLocked posts releases for every button and modifier we
// injected and still hold, so Close never leaves anything stuck.
func (p *darwinPlatform) releaseInjectedLocked() {
	if p.src == nil {
		return
	}
	if p.injButtons != 0 {
		if pos, err := p.CursorPos(); err == nil {
			for _, b := range [...]Button{BtnLeft, BtnRight, BtnMiddle, BtnBack, BtnForward} {
				typ, btn, _ := buttonEventType(b, false)
				if p.injButtons&(1<<btn) != 0 {
					_ = p.postButtonLocked(typ, btn, false, pos, p.clicks.up(b))
				}
			}
		}
		p.injButtons = 0
	}
	for _, hid := range p.inj.keys.list() {
		p.inj.keys.set(hid, false)
		if hid == keymap.KeyCapsLock {
			continue // a Caps Lock release is a no-op; never toggle on Close
		}
		if nx, ok := mediaNXKey(hid); ok {
			C.ms_post_media(C.int(nx), 0, 0)
			continue
		}
		if kc, ok := keymap.HIDToMac(hid); ok {
			flags := p.inj.flags() | keyExtraFlags(kc)
			C.ms_post_key(p.src, C.int(kc), 0, 0, 0, C.uint64_t(flags))
		}
	}
	for i := uint16(0); i < 8; i++ {
		bit := uint8(1) << i
		if p.inj.mods&bit == 0 {
			continue
		}
		p.inj.mods &^= bit
		if kc, ok := keymap.HIDToMac(keymap.LeftCtrl + i); ok {
			C.ms_post_key(p.src, C.int(kc), 0, 1, 0, C.uint64_t(p.inj.flags()))
		}
	}
}

func (p *darwinPlatform) ClipboardText() (string, error) {
	var n C.size_t
	buf := C.ms_clipboard_get(&n)
	if buf == nil {
		return "", nil // no text on the pasteboard
	}
	defer C.free(unsafe.Pointer(buf))
	if n > C.size_t(1<<30) {
		return "", errors.New("platform: clipboard text too large")
	}
	return C.GoStringN(buf, C.int(n)), nil
}

func (p *darwinPlatform) SetClipboardText(s string) error {
	// Text from Windows uses CRLF; macOS apps expect LF.
	if strings.Contains(s, "\r\n") {
		s = strings.ReplaceAll(s, "\r\n", "\n")
	}
	s = strings.ToValidUTF8(s, "�")
	cs := C.CString(s) // copies; NSString copies again, then we free
	defer C.free(unsafe.Pointer(cs))
	if C.ms_clipboard_set(cs, C.size_t(len(s))) != 0 {
		return errClipboardSet
	}
	return nil
}

func (p *darwinPlatform) Close() error {
	p.dragMu.Lock()
	var dragErr error
	if p.dragRequest != nil {
		dragErr = p.cancelDragLocked(C.ms_drag_status(p.dragRequest) != C.MS_DRAG_ENDED)
	}
	p.dragPress.Store(nil)
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		p.dragMu.Unlock()
		return nil
	}
	p.closed = true
	if p.grabbed || p.started {
		// Even if we think we are not grabbed: guarantees an associated,
		// visible cursor on the way out.
		C.ms_set_grab(0, 0, 0)
		p.grabbed = false
	}
	p.releaseInjectedLocked()
	if p.dragRequest != nil {
		C.ms_drag_release(p.dragRequest)
		p.dragRequest = nil
	}
	started := p.started
	p.mu.Unlock()
	p.dragMu.Unlock()

	// Stop the tap without holding mu: the handler may call back into us.
	if started {
		C.ms_tap_stop()
		<-p.tapDone
		p.observeDragButton(false) // clear a down that raced with Close
		activePlatform.CompareAndSwap(p, nil)
	}

	p.mu.Lock()
	if p.src != nil {
		C.ms_source_release(p.src)
		p.src = nil
	}
	p.mu.Unlock()
	return dragErr
}

// WaitForPermissions asks macOS for Accessibility and Input Monitoring (each
// prompt appears only once per app) and then waits, polling, until both are
// granted. Quitting right after asking would let a login item exit before
// the user could answer. It gives up after limit, so a supervisor such as
// launchd can relaunch a fresh process: some grants only take effect in a
// new process.
func (p *darwinPlatform) WaitForPermissions(done <-chan struct{}, limit time.Duration, logf func(string, ...any)) error {
	prompt := C.int(1)
	if v := os.Getenv(noPromptEnv); v != "" && v != "0" {
		prompt = 0
	}
	ax := C.ms_ax_trusted(prompt) != 0
	listen := C.ms_listen_access(prompt) != 0
	if (ax && listen) || C.ms_tap_probe() != 0 {
		return nil
	}
	logf("macOS: waiting for permission. Allow Crossdesk in the pop-ups, or in System Settings > Privacy & Security (Accessibility: %v, Input Monitoring: %v)", ax, listen)
	deadline := time.Now().Add(limit)
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return errors.New("platform: stopped while waiting for permissions")
		case <-tick.C:
		}
		ax = C.ms_ax_trusted(0) != 0
		listen = C.ms_listen_access(0) != 0
		if (ax && listen) || C.ms_tap_probe() != 0 {
			logf("macOS: permissions granted")
			return nil
		}
		if time.Now().After(deadline) {
			return permissionError(ax, listen, C.ms_post_access(0) != 0)
		}
	}
}
