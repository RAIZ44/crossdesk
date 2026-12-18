//go:build windows

package platform

// Windows implementation of Platform, in pure Go (syscall + unsafe, no cgo)
// so it can be cross-compiled with CGO_ENABLED=0.
//
// Threads:
//   - The hook thread: a goroutine locked to its OS thread that installs
//     WH_MOUSE_LL and WH_KEYBOARD_LL and pumps GetMessageW. Windows calls the
//     hook procedures on this thread from inside GetMessageW; the handler is
//     called from there. Grab transitions are also executed on this thread
//     (SetGrab posts it a message) so they are serialized with the hook
//     callbacks and a callback never sees half of a transition.
//   - Any goroutine: injection, displays, clipboard, SetGrab.
//
// Elevation: see WindowsUIPIHint. Input to/from elevated windows is blocked
// by UIPI unless this process is elevated too; this cannot be detected from
// SendInput's result, so callers should print the hint once at startup.

import (
	"errors"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/RAIZ44/crossdesk/internal/keymap"
)

// winActive is the instance whose hooks are installed. The hook callbacks
// are process-global (syscall.NewCallback slots are limited and are created
// once), so they find their instance through this pointer.
var winActive atomic.Pointer[winPlatform]

var (
	winSetupOnce sync.Once
	winHInstance uintptr // module handle of the executable

	// Callback trampolines, created exactly once per process: the runtime
	// supports only a fixed number of NewCallback slots and never frees them.
	winMouseCB, winKbdCB, winEnumCB, winCtrlCB uintptr
)

type winPlatform struct {
	handler Handler // set once in Start before the hook thread exists

	startMu  sync.Mutex
	started  bool
	closed   bool
	hookDone chan struct{} // closed when the hook thread exits

	hookTid   atomic.Uint32  // hook thread id while its message loop runs, else 0
	mouseHook atomic.Uintptr // HHOOK
	kbdHook   atomic.Uintptr // HHOOK

	// Grab state used by the hook callbacks. Written only by syncGrab (and
	// intPark by a display refresh while grabbed).
	grabbed   atomic.Bool
	grabEpoch atomic.Uint64 // incremented at every ungrabbed -> grabbed transition
	intPark   atomic.Uint64 // packed: where the cursor is physically pinned
	repPark   atomic.Uint64 // packed: park point requested by the caller
	last      atomic.Uint64 // packed: last known cursor position (ungrabbed deltas)

	// Warps done outside a hook callback (see winGrabTrack): the positions
	// the cursor was warped away from since the hook last looked.
	warpSeq   atomic.Uint64 // bumped by noteWarp
	warpMu    sync.Mutex
	warpAcked uint64 // warpSeq value the hook has consumed (guarded by warpMu)
	warpFirst winXY  // origin of the first unconsumed warp (guarded by warpMu)
	warpLast  winXY  // origin of the latest unconsumed warp (guarded by warpMu)

	// Watchdog and display refresh (see monitorLoop).
	lastHookTick atomic.Uint32 // GetTickCount at the latest hook callback
	refreshReq   chan struct{} // buffered(1): display layout may have changed
	monStop      chan struct{} // closed by Close
	faultMu      sync.Mutex
	fault        error // reported by the next SetGrab (ErrInputHookLost)

	// Deferred cursor restore after an ungrab (see scheduleCursorRestore).
	curMu      sync.Mutex
	curGen     uint64
	curPending bool
	curTimer   *time.Timer

	hidVK       [256]atomic.Uint32 // HID usage -> virtual key last reported by the hook (IsKeyDown)
	lastCtrlKey atomic.Int64       // UnixNano of the last key-down injected with Ctrl held (console handler)

	// Desired grab state, published by SetGrab and applied by syncGrab.
	grabMu     sync.Mutex // serializes SetGrab
	syncMu     sync.Mutex // serializes syncGrab; guards syncErr
	syncErr    error
	wantGrab   atomic.Bool
	wantSeq    atomic.Uint64
	appliedSeq atomic.Uint64
	grabAck    chan struct{}

	rects atomic.Pointer[[]winRect] // display cache for the hook's clamping

	// Hook-thread-only state. The scratch values are heap resident, so
	// passing their addresses to syscalls does not allocate.
	hookMsg      winMSG
	hookPt       winPoint
	hookWarpSeen uint64
	hookWarps    [2]winXY
	track        winGrabTrack
	keyEpoch     [256]uint64 // grab epoch keyHeld[vk] belongs to
	keyHeld      [256]bool   // while grabbed: key down per virtual key
	lastDownVK   uint32
	lastDownTime uint32
	haveLastDown bool

	// Injection state.
	injMu    sync.Mutex
	inbuf    [2]winInput
	keysDown [256]bool
	btnDown  [BtnForward + 1]bool
	accX     float64
	accY     float64

	clipMu sync.Mutex

	physicalLeft      atomic.Bool
	physicalLeftEpoch atomic.Uint64
	oleMu             sync.Mutex
	ole               *winOLE
	oleClosed         bool
}

// New initializes process-wide state (DPI awareness first, before anything
// reads coordinates), restores the system cursors in case a previous run
// crashed while they were hidden, and returns the Windows platform.
func New() (Platform, error) {
	if err := winCheckProcs(); err != nil {
		return nil, err
	}
	winSetupProcess()
	// Crash recovery: a previous instance may have died with the system
	// cursors replaced by blank ones (that change outlives the process).
	_ = winRestoreCursors()

	p := &winPlatform{
		grabAck:    make(chan struct{}, 1),
		hookDone:   make(chan struct{}),
		refreshReq: make(chan struct{}, 1),
		monStop:    make(chan struct{}),
	}
	// Create the helper windows now rather than at the first grab or
	// clipboard write (best effort: without them grabs do not take the
	// foreground and the clipboard is opened without an owner).
	winGrabWindow()
	winClipboardOwner()
	if rs, err := winEnumDisplays(); err == nil {
		p.rects.Store(&rs)
	}
	if pt, err := winGetCursorPos(); err == nil {
		p.last.Store(winPack(pt.x, pt.y))
	}
	return p, nil
}

func winSetupProcess() {
	winSetupOnce.Do(func() {
		winSetDPIAwareness()
		h, _, _ := procGetModuleHandleW.Call(0)
		winHInstance = h
		winMouseCB = syscall.NewCallback(winMouseProc)
		winKbdCB = syscall.NewCallback(winKbdProc)
		winEnumCB = syscall.NewCallback(winEnumMonitorProc)
		winCtrlCB = syscall.NewCallback(winConsoleCtrlProc)
		// Restores the cursors on Ctrl+C / console close / logoff / shutdown.
		// Fails harmlessly (and is never invoked) without a console.
		_, _, _ = procSetConsoleCtrlHandler.Call(winCtrlCB, 1)
		winDisableQuickEdit()
	})
}

// winSetDPIAwareness makes coordinates physical pixels on every monitor:
// Per-Monitor-V2 (Win10 1703+), else shcore Per-Monitor (8.1+), else
// system-aware. "Access denied" means the awareness was already fixed (by a
// manifest or an earlier call) and is accepted as final.
func winSetDPIAwareness() {
	if procSetProcessDpiAwarenessContext.Find() == nil {
		r, _, err := procSetProcessDpiAwarenessContext.Call(winDPIContextPerMonitorV2)
		if uint32(r) != 0 {
			return
		}
		if en, ok := err.(syscall.Errno); ok && en == winErrorAccessDenied {
			return
		}
		// ERROR_INVALID_PARAMETER: V2 unsupported (1607 and older); fall back.
	}
	if sh := winShcore(); sh != nil {
		if proc := sh.NewProc("SetProcessDpiAwareness"); proc.Find() == nil {
			hr, _, _ := proc.Call(winProcessPerMonitorDPIAware)
			if uint32(hr) == 0 || uint32(hr) == winEAccessDenied {
				return
			}
		}
	}
	if procSetProcessDPIAware.Find() == nil {
		_, _, _ = procSetProcessDPIAware.Call()
	}
}

func (p *winPlatform) OS() string { return "windows" }

// winEnum collects EnumDisplayMonitors results; the callback is global, so
// enumerations are serialized.
var winEnum struct {
	mu    sync.Mutex
	rects []winRect
}

// winEnumMonitorProc is the MONITORENUMPROC:
// BOOL CALLBACK(HMONITOR, HDC, LPRECT lprcMonitor, LPARAM).
func winEnumMonitorProc(hmon, hdc, lprc, data uintptr) (ret uintptr) {
	ret = 1 // continue enumeration
	defer func() { _ = recover() }()
	mi := winMonitorInfo{cbSize: uint32(unsafe.Sizeof(winMonitorInfo{}))}
	var rc winRECT
	if r, _, _ := procGetMonitorInfoW.Call(hmon, uintptr(unsafe.Pointer(&mi))); uint32(r) != 0 {
		rc = mi.rcMonitor
	} else if lprc != 0 {
		// With a NULL HDC, lprcMonitor is the monitor rectangle in
		// virtual-screen coordinates.
		rc = *winPtr[winRECT](lprc)
	} else {
		return ret
	}
	r := winRect{minX: rc.left, minY: rc.top, maxX: rc.right, maxY: rc.bottom}
	if !r.empty() {
		winEnum.rects = append(winEnum.rects, r)
	}
	return ret
}

func winEnumDisplays() ([]winRect, error) {
	winEnum.mu.Lock()
	defer winEnum.mu.Unlock()
	winEnum.rects = winEnum.rects[:0]
	r, _, err := procEnumDisplayMonitors.Call(0, 0, winEnumCB, 0)
	if uint32(r) == 0 {
		return nil, winCallErr("EnumDisplayMonitors", err)
	}
	if len(winEnum.rects) == 0 {
		return nil, errors.New("platform: no active displays")
	}
	out := make([]winRect, len(winEnum.rects))
	copy(out, winEnum.rects)
	return out, nil
}

func (p *winPlatform) cachedRects() []winRect {
	if rs := p.rects.Load(); rs != nil {
		return *rs
	}
	return nil
}

// refreshRects re-enumerates displays, falling back to the cache.
func (p *winPlatform) refreshRects() []winRect {
	if rs, err := winEnumDisplays(); err == nil {
		p.rects.Store(&rs)
		return rs
	}
	return p.cachedRects()
}

func (p *winPlatform) Displays() ([]Rect, error) {
	rs, err := winEnumDisplays()
	if err != nil {
		return nil, err
	}
	p.rects.Store(&rs)
	out := make([]Rect, len(rs))
	for i, r := range rs {
		out[i] = Rect{MinX: float64(r.minX), MinY: float64(r.minY), MaxX: float64(r.maxX), MaxY: float64(r.maxY)}
	}
	return out, nil
}

func (p *winPlatform) CursorPos() (Point, error) {
	pt, err := winGetCursorPos()
	if err != nil {
		return Point{}, err
	}
	return Point{X: float64(pt.x), Y: float64(pt.y)}, nil
}

var errWinBadPoint = errors.New("platform: invalid coordinates")

// WarpCursor uses SetCursorPos, which moves the cursor without synthesizing
// mouse input (it does not go through SendInput or the low-level hook), and
// resets the hook's delta baseline so the jump is not reported as motion.
//
// After an ungrab the cursors are still hidden (see scheduleCursorRestore);
// they are shown here, once the cursor is at its final position, so it never
// flashes at the old park point.
func (p *winPlatform) WarpCursor(pt Point) error {
	x, y, ok := winRoundPoint(pt)
	if !ok {
		return errWinBadPoint
	}
	err := p.warpTo(x, y)
	if err == nil {
		cx, cy := winClamp(x, y, p.cachedRects())
		p.last.Store(winPack(cx, cy))
	}
	p.restoreCursorsIfPending()
	return err
}

// warpTo moves the cursor with SetCursorPos and records where it came from
// for the hook's warp-race filter.
func (p *winPlatform) warpTo(x, y int32) error {
	if from, err := winGetCursorPos(); err == nil && (from.x != x || from.y != y) {
		p.noteWarp(winXY{from.x, from.y})
	}
	return winSetCursorPos(x, y)
}

// noteWarp records that the cursor was warped away from `from` outside a
// hook callback.
func (p *winPlatform) noteWarp(from winXY) {
	p.warpMu.Lock()
	if p.warpSeq.Load() == p.warpAcked {
		p.warpFirst = from
	}
	p.warpLast = from
	p.warpSeq.Add(1)
	p.warpMu.Unlock()
}

// takeWarps (hook thread) returns the origins of the warps done since the
// previous call, in a hook-owned buffer. Allocation-free.
func (p *winPlatform) takeWarps() []winXY {
	if p.warpSeq.Load() == p.hookWarpSeen {
		return nil
	}
	p.warpMu.Lock()
	first, last := p.warpFirst, p.warpLast
	p.warpAcked = p.warpSeq.Load()
	p.hookWarpSeen = p.warpAcked
	p.warpMu.Unlock()
	p.hookWarps[0] = first
	if last == first {
		return p.hookWarps[:1]
	}
	p.hookWarps[1] = last
	return p.hookWarps[:2]
}

// IsKeyDown reports GetAsyncKeyState for the key's virtual key. The virtual
// key a scancode produces depends on the keyboard layout (and, for the
// keypad, on NumLock), so every candidate is checked: the one the hook last
// reported for this key, the fixed one for keys injected by virtual key, the
// foreground layout's mapping of the scancode and both keypad variants. A
// key counts as down if any candidate is, which errs on the side of keeping
// tracked state.
func (p *winPlatform) IsKeyDown(hid uint16) bool {
	var c [5]uint16
	n := 0
	add := func(vk uint16) {
		if vk != 0 && vk < 0xFF && n < len(c) {
			c[n] = vk
			n++
		}
	}
	if int(hid) < len(p.hidVK) {
		add(uint16(p.hidVK[hid].Load()))
	}
	if vk, ok := keymap.HIDToWinVK(hid); ok {
		add(vk)
	}
	if on, off, ok := winKeypadVKs(hid); ok {
		add(on)
		add(off)
	} else if scan, ext, ok := keymap.HIDToWin(hid); ok {
		code := uintptr(scan)
		if ext {
			code |= 0xE000
		}
		var hkl uintptr
		if fg := winForegroundWindow(); fg != 0 {
			tid, _, _ := procGetWindowThreadProcessId.Call(fg, 0)
			hkl, _, _ = procGetKeyboardLayout.Call(uintptr(uint32(tid)))
		}
		if hkl == 0 {
			hkl, _, _ = procGetKeyboardLayout.Call(0)
		}
		vk, _, _ := procMapVirtualKeyExW.Call(code, winMapVKVscToVKEx, hkl)
		add(uint16(uint32(vk)))
	}
	for _, vk := range c[:n] {
		if winAsyncKeyDown(uint32(vk)) {
			return true
		}
	}
	return false
}

// winAsyncKeyDown reports the async key state's "down" bit for vk.
func winAsyncKeyDown(vk uint32) bool {
	r, _, _ := procGetAsyncKeyState.Call(uintptr(vk))
	return uint16(r)&0x8000 != 0
}

// Start installs the low-level hooks on a dedicated thread and returns once
// they are live.
func (p *winPlatform) Start(h Handler) error {
	if h == nil {
		return errors.New("platform: Start with nil handler")
	}
	p.startMu.Lock()
	defer p.startMu.Unlock()
	if p.closed {
		return errors.New("platform: Start after Close")
	}
	if p.started {
		return errors.New("platform: already started")
	}
	if !winActive.CompareAndSwap(nil, p) {
		return errors.New("platform: another instance is already capturing input")
	}
	p.handler = h
	p.refreshRects()
	if pt, err := winGetCursorPos(); err == nil {
		p.last.Store(winPack(pt.x, pt.y))
	}
	ready := make(chan error, 1)
	done := make(chan struct{})
	p.hookDone = done
	go p.hookLoop(ready, done)
	if err := <-ready; err != nil {
		winActive.CompareAndSwap(p, nil)
		return err
	}
	p.started = true
	go p.monitorLoop(p.monStop)
	return nil
}

// SetGrab implements Platform.SetGrab. The state change itself runs on the
// hook thread (see syncGrab); hiding/showing the cursor and taking the
// foreground run outside the hook thread, because replacing 14 system
// cursors takes a few milliseconds, foreground changes can stall on a hung
// application, and every millisecond the hook thread is busy stalls the
// system-wide input queue.
//
// Grab order: take the foreground (refusing the grab, before anything
// visible changes, if an elevated window keeps it), hide the cursors, then
// pin. Ungrab order: unpin to the requested park point, give the foreground
// back, and show the cursors only once the cursor is at its final position
// (the caller's WarpCursor right after this, or a short timeout).
func (p *winPlatform) SetGrab(on bool, park Point) error {
	p.grabMu.Lock()
	defer p.grabMu.Unlock()
	if on {
		x, y, ok := winRoundPoint(park)
		if !ok {
			return errWinBadPoint
		}
		if err := p.takeFault(); err != nil {
			return err
		}
		ix, iy := winParkFor(x, y, p.refreshRects())
		if err := p.takeForeground(ix, iy); err != nil {
			return err
		}
		p.repPark.Store(winPack(x, y))
		p.intPark.Store(winPack(ix, iy))
		// Cursor hiding is best effort per the Platform contract: a failure
		// leaves a visible but pinned cursor, which is harmless.
		p.hideCursorsNow()
		// Low-level hooks run newest-first. Key remappers (PowerToys,
		// AutoHotkey) also use them, and if one was installed after ours it
		// would see each physical key first, swallow it and inject its
		// remapped key instead: what reaches the other computer would then
		// depend on which program started last. Reinstalling our hooks at
		// the start of every grab makes them the newest, so the peer always
		// gets the physical keys. The hook thread handles this before the
		// grab sync posted below.
		if !p.wantGrab.Load() {
			if tid := p.hookTid.Load(); tid != 0 {
				_, _, _ = procPostThreadMessageW.Call(uintptr(tid), winWMAppRehook, 0, 0)
			}
		}
	}
	p.wantGrab.Store(on)
	seq := p.wantSeq.Add(1)
	p.requestSync(seq)

	p.syncMu.Lock()
	err := p.syncErr
	p.syncMu.Unlock()

	if !on {
		p.releaseForeground()
		p.scheduleCursorRestore()
		p.refreshRects()
		if ferr := p.takeFault(); ferr != nil && err == nil {
			err = ferr
		}
	}
	return err
}

// winForegroundTimeout bounds how long a grab waits for the grab window
// thread to take the foreground.
const winForegroundTimeout = 250 * time.Millisecond

// takeForeground puts the grab window under the park point and makes it the
// foreground window. If that fails and the foreground window belongs to a
// higher-integrity process, the grab is refused: our hooks would not see the
// keyboard input going to it.
func (p *winPlatform) takeForeground(ix, iy int32) error {
	w := winGrabWindow()
	if w != nil {
		w.call(func() { winGrabActivate(w.hwnd, ix, iy) }, winForegroundTimeout)
	}
	fg := winForegroundWindow()
	if fg == 0 || (w != nil && fg == w.hwnd) {
		return nil
	}
	if winForegroundElevated(fg) {
		if w != nil {
			w.post(func() { winGrabDeactivate(w.hwnd) })
		}
		return ErrElevatedForeground
	}
	return nil
}

// releaseForeground hands the foreground back to the window that had it
// before the grab and hides the grab window (asynchronously).
func (p *winPlatform) releaseForeground() {
	if w := winGrabWindow(); w != nil {
		w.post(func() { winGrabDeactivate(w.hwnd) })
	}
}

// takeFault returns (and clears) a fault recorded by the watchdog.
func (p *winPlatform) takeFault() error {
	p.faultMu.Lock()
	defer p.faultMu.Unlock()
	err := p.fault
	p.fault = nil
	return err
}

// winCursorRestoreDelay bounds how long the cursors stay hidden after an
// ungrab when no WarpCursor follows.
const winCursorRestoreDelay = 100 * time.Millisecond

// hideCursorsNow cancels a pending deferred restore and hides the cursors.
func (p *winPlatform) hideCursorsNow() {
	p.curMu.Lock()
	defer p.curMu.Unlock()
	p.curGen++
	p.curPending = false
	if p.curTimer != nil {
		p.curTimer.Stop()
		p.curTimer = nil
	}
	_ = winHideCursors()
}

// scheduleCursorRestore shows the cursors at the next WarpCursor, or after
// winCursorRestoreDelay, whichever comes first, unless a new grab hides
// them again before that.
func (p *winPlatform) scheduleCursorRestore() {
	p.curMu.Lock()
	defer p.curMu.Unlock()
	if !winCursorHidden.Load() || p.curPending {
		return
	}
	p.curGen++
	gen := p.curGen
	p.curPending = true
	p.curTimer = time.AfterFunc(winCursorRestoreDelay, func() {
		p.curMu.Lock()
		defer p.curMu.Unlock()
		if p.curPending && p.curGen == gen {
			p.curPending = false
			p.curTimer = nil
			_ = winRestoreCursors()
		}
	})
}

// restoreCursorsIfPending shows the cursors now if an ungrab deferred it.
func (p *winPlatform) restoreCursorsIfPending() {
	p.curMu.Lock()
	defer p.curMu.Unlock()
	if !p.curPending {
		return
	}
	p.curPending = false
	if p.curTimer != nil {
		p.curTimer.Stop()
		p.curTimer = nil
	}
	_ = winRestoreCursors()
}

// restoreCursorsNow cancels any deferral and shows the cursors.
func (p *winPlatform) restoreCursorsNow() error {
	p.curMu.Lock()
	defer p.curMu.Unlock()
	p.curGen++
	p.curPending = false
	if p.curTimer != nil {
		p.curTimer.Stop()
		p.curTimer = nil
	}
	return winRestoreCursors()
}

// requestSync gets syncGrab executed for sequence number seq, on the hook
// thread when it is running, otherwise (or if it does not respond within
// 500ms, or if we ARE the hook thread) directly.
func (p *winPlatform) requestSync(seq uint64) {
	tid := p.hookTid.Load()
	if tid == 0 || winCurrentThreadID() == tid {
		p.syncGrab()
		return
	}
	select { // drop a stale wake-up from an earlier, timed-out request
	case <-p.grabAck:
	default:
	}
	r, _, _ := procPostThreadMessageW.Call(uintptr(tid), winWMAppSyncGrab, 0, 0)
	if uint32(r) == 0 {
		p.syncGrab()
		return
	}
	timer := time.NewTimer(500 * time.Millisecond)
	defer timer.Stop()
	for p.appliedSeq.Load() < seq {
		select {
		case <-p.grabAck:
		case <-timer.C:
			p.syncGrab()
			return
		}
	}
}

// syncGrab applies the latest desired grab state. It is idempotent, so stale
// or duplicate requests are harmless.
func (p *winPlatform) syncGrab() {
	p.syncMu.Lock()
	defer p.syncMu.Unlock()
	// Read seq before the state: SetGrab publishes the state before bumping
	// seq, so the state read here is at least as new as seq.
	seq := p.wantSeq.Load()
	var err error
	if p.wantGrab.Load() {
		x, y := winUnpack(p.intPark.Load())
		if !p.grabbed.Load() {
			p.grabEpoch.Add(1)
			p.lastHookTick.Store(winTickCount())
		}
		// grabbed is published BEFORE the warp: a move the system computed
		// before it is then measured against the real cursor position or
		// recognised by the warp filter (winGrabTrack), never read as an
		// ungrabbed jump.
		p.grabbed.Store(true)
		err = p.warpTo(x, y)
		p.last.Store(winPack(x, y))
	} else if p.grabbed.Load() {
		p.grabbed.Store(false)
		// Put the cursor back where the caller parked it (the internal pin
		// point is the display center, see winParkFor). The cursors are
		// still hidden; see scheduleCursorRestore.
		x, y := winUnpack(p.repPark.Load())
		err = p.warpTo(x, y)
		cx, cy := winClamp(x, y, p.cachedRects())
		p.last.Store(winPack(cx, cy))
	}
	p.syncErr = err
	if seq > p.appliedSeq.Load() {
		p.appliedSeq.Store(seq)
	}
	select {
	case p.grabAck <- struct{}{}:
	default:
	}
}

// Close ungrabs, releases anything still injected down, restores the
// cursors and removes the hooks. Safe to call more than once.
func (p *winPlatform) Close() error {
	p.startMu.Lock()
	if p.closed {
		p.startMu.Unlock()
		return nil
	}
	p.closed = true
	started := p.started
	done := p.hookDone
	p.startMu.Unlock()

	var errs []error
	if err := p.closeOLE(); err != nil {
		errs = append(errs, err)
	}
	if err := p.SetGrab(false, Point{}); err != nil && !errors.Is(err, ErrInputHookLost) {
		errs = append(errs, err)
	}
	p.releaseInjected()
	if err := p.restoreCursorsNow(); err != nil {
		errs = append(errs, err)
	}
	if started {
		close(p.monStop)
	}
	winRestoreQuickEdit()

	if started {
		stopped := false
		if tid := p.hookTid.Load(); tid != 0 {
			r, _, _ := procPostThreadMessageW.Call(uintptr(tid), winWMQuit, 0, 0)
			if uint32(r) != 0 && winCurrentThreadID() != tid {
				select {
				case <-done:
					stopped = true
				case <-time.After(2 * time.Second):
				}
			}
		}
		if !stopped {
			// Hook thread wedged, already gone, or we are on it: unhook from
			// here. unhookAll is idempotent with the hook thread's own.
			p.unhookAll()
		}
	}
	winActive.CompareAndSwap(p, nil)
	return errors.Join(errs...)
}
