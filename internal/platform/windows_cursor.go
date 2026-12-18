//go:build windows

package platform

import (
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

// Cursor hiding while grabbed.
//
// Windows has no "hide the cursor for every process" call (ShowCursor only
// affects the calling thread's windows). Instead every standard system
// cursor is replaced with a fully transparent one via SetSystemCursor. That
// replacement is session-wide and OUTLIVES the process, so the originals are
// restored with SystemParametersInfoW(SPI_SETCURSORS), which reloads the
// user's cursor scheme: on ungrab, on Close, from the console control
// handler (Ctrl+C, console closed, logoff, shutdown) and at every New (to
// repair a previous run that crashed while grabbed). Cursors set by
// applications themselves (custom, non-system cursors) stay visible; that is
// accepted as best effort.

var (
	winCursorMu     sync.Mutex  // serializes hide and restore
	winCursorHidden atomic.Bool // our blank cursors may be installed
	// winNoHide is set once the console handler has run: the process is going
	// away, so cursors must not be hidden again by a late SetGrab.
	winNoHide atomic.Bool
)

// 32x32 monochrome planes, one bit per pixel, rows WORD-aligned (4 bytes
// per row). AND=1 / XOR=0 is "transparent" (screen pixel unchanged).
const (
	winBlankCursorSize  = 32
	winBlankCursorBytes = winBlankCursorSize * winBlankCursorSize / 8
)

var (
	winBlankAND = func() (a [winBlankCursorBytes]byte) {
		for i := range a {
			a[i] = 0xFF
		}
		return a
	}()
	winBlankXOR [winBlankCursorBytes]byte
)

// winHideCursors replaces every OCR_* system cursor with a blank one.
// SetSystemCursor takes ownership of (and later destroys) the handle it is
// given, so a fresh cursor is created for each id; on failure the handle is
// still ours and is destroyed here.
func winHideCursors() error {
	if winNoHide.Load() {
		return nil
	}
	winCursorMu.Lock()
	defer winCursorMu.Unlock()
	if winCursorHidden.Load() {
		return nil
	}
	// Mark first, so any restore path that races with a partial hide still
	// runs.
	winCursorHidden.Store(true)
	var firstErr error
	for _, id := range winOCRIDs {
		h, _, err := procCreateCursor.Call(winHInstance, 0, 0,
			winBlankCursorSize, winBlankCursorSize,
			uintptr(unsafe.Pointer(&winBlankAND[0])), uintptr(unsafe.Pointer(&winBlankXOR[0])))
		if h == 0 {
			if firstErr == nil {
				firstErr = winCallErr("CreateCursor", err)
			}
			continue
		}
		if r, _, err := procSetSystemCursor.Call(h, uintptr(id)); uint32(r) == 0 {
			_, _, _ = procDestroyCursor.Call(h)
			if firstErr == nil {
				firstErr = winCallErr("SetSystemCursor", err)
			}
		}
	}
	return firstErr
}

// winRestoreCursors reloads the user's system cursor scheme.
func winRestoreCursors() error {
	winCursorMu.Lock()
	defer winCursorMu.Unlock()
	r, _, err := procSystemParametersInfoW.Call(winSPISetCursors, 0, 0, 0)
	if uint32(r) == 0 {
		return winCallErr("SystemParametersInfoW(SPI_SETCURSORS)", err)
	}
	winCursorHidden.Store(false)
	return nil
}

// winConsoleCtrlProc is the HandlerRoutine: BOOL WINAPI(DWORD dwCtrlType).
// Windows calls it on a new thread. It restores the cursors and stops
// suppressing input so the user has a working mouse while the program shuts
// down, then returns FALSE so the next handler (the Go runtime's, which turns
// the event into os.Interrupt / SIGTERM for os/signal) still runs.
//
// Exception: a Ctrl+C / Ctrl+Break that we injected ourselves (the peer's
// Cmd+C arrives here as Ctrl+C, and the Crossdesk console may well be the
// focused window) is swallowed (TRUE: handled, no further handlers), so it
// cannot shut Crossdesk down mid-session.
func winConsoleCtrlProc(ctrlType uintptr) (ret uintptr) {
	defer func() { _ = recover() }()
	if ct := uint32(ctrlType); ct == winCtrlCEvent || ct == winCtrlBreakEvent {
		if p := winActive.Load(); p != nil && winCtrlComboRecent(time.Now().UnixNano(), p.lastCtrlKey.Load()) {
			return 1
		}
	}
	winNoHide.Store(true)
	if p := winActive.Load(); p != nil {
		p.wantGrab.Store(false)
		p.wantSeq.Add(1)
		p.grabbed.Store(false)
	}
	_ = winRestoreCursors()
	return 0
}

// Console QuickEdit. With QuickEdit on (the conhost default), clicking into
// the console starts a selection, and while it is active every write to the
// console blocks; a log line written mid-grab would then stall the core with
// all input suppressed. It is turned off at startup and the original mode
// restored by Close.
var winQuickEdit struct {
	mu      sync.Mutex
	handle  syscall.Handle
	orig    uint32
	changed bool
}

func winDisableQuickEdit() {
	h, err := syscall.GetStdHandle(winStdInputHandle)
	if err != nil || h == 0 || h == syscall.InvalidHandle {
		return
	}
	var mode uint32
	if syscall.GetConsoleMode(h, &mode) != nil {
		return // not a console (redirected input, no console)
	}
	n, change := winQuickEditOff(mode)
	if !change {
		return
	}
	if r, _, _ := procSetConsoleMode.Call(uintptr(h), uintptr(n)); uint32(r) == 0 {
		return
	}
	winQuickEdit.mu.Lock()
	winQuickEdit.handle, winQuickEdit.orig, winQuickEdit.changed = h, mode, true
	winQuickEdit.mu.Unlock()
}

// winRestoreQuickEdit puts back the console input mode found at startup
// (the console outlives us and belongs to the user's shell).
func winRestoreQuickEdit() {
	winQuickEdit.mu.Lock()
	defer winQuickEdit.mu.Unlock()
	if !winQuickEdit.changed {
		return
	}
	winQuickEdit.changed = false
	// ENABLE_EXTENDED_FLAGS is needed for the QuickEdit bit to be applied.
	_, _, _ = procSetConsoleMode.Call(uintptr(winQuickEdit.handle), uintptr(winQuickEdit.orig|winEnableExtendedFlags))
}
