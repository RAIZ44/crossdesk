//go:build windows

package platform

// Helper windows, each on its own locked OS thread with a message loop:
//
//   - The clipboard owner: a message-only window (parent HWND_MESSAGE) passed
//     to OpenClipboard. SetClipboardData after EmptyClipboard is documented
//     to fail when the clipboard was opened with a NULL owner.
//   - The grab window: a tiny, practically invisible (alpha 1/255), topmost
//     tool window. On grab it is put under the pinned cursor and brought to
//     the foreground, so that while grabbed neither the keyboard focus nor
//     the window under the cursor belongs to an elevated process (UIPI would
//     hide that input from our non-elevated hooks); the previous foreground
//     window is restored on ungrab. Being a top-level window it also receives
//     WM_DISPLAYCHANGE, which refreshes the display cache.
//
// Neither lives on the hook thread: AttachThreadInput/SetForegroundWindow
// can block on a hung foreground application, and a clipboard owner is sent
// messages by other processes; a stall on the hook thread would freeze the
// system's input. The two are separate so that a foreground stall never
// delays clipboard traffic and vice versa.

import (
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

// winWndThread is a locked OS thread that owns one window, pumps its
// messages and runs functions posted to it.
type winWndThread struct {
	hwnd uintptr // written before the thread is published; read-only after
	tid  uint32

	mu   sync.Mutex
	reqs []*winWndReq
	msg  winMSG // thread-only scratch
}

type winWndReq struct{ f func() }

var (
	winWndClassOnce sync.Once
	winWndClassErr  error
	winWndClassName = syscall.StringToUTF16Ptr("CrossdeskHelperWindow")
	winWndTitle     = syscall.StringToUTF16Ptr("Crossdesk")
	winWndProcCB    uintptr

	winClipWndOnce sync.Once
	winClipWnd     *winWndThread // nil if it could not be created
	winGrabWndOnce sync.Once
	winGrabWnd     *winWndThread // nil if it could not be created
)

// winRegisterWndClass registers the window class shared by the helper
// windows. Its cursor is a blank one, so a window of ours under the pinned
// cursor never shows an application's custom cursor while grabbed.
func winRegisterWndClass() error {
	winWndClassOnce.Do(func() {
		winWndProcCB = syscall.NewCallback(winWndProc)
		cur, _, _ := procCreateCursor.Call(winHInstance, 0, 0,
			winBlankCursorSize, winBlankCursorSize,
			uintptr(unsafe.Pointer(&winBlankAND[0])), uintptr(unsafe.Pointer(&winBlankXOR[0])))
		wc := winWndClassEx{
			cbSize:        uint32(unsafe.Sizeof(winWndClassEx{})),
			lpfnWndProc:   winWndProcCB,
			hInstance:     winHInstance,
			hCursor:       cur, // 0 on failure: no class cursor
			lpszClassName: winWndClassName,
		}
		if r, _, err := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); uint16(r) == 0 {
			winWndClassErr = winCallErr("RegisterClassExW", err)
		}
	})
	return winWndClassErr
}

// winWndProc is the WNDPROC: LRESULT CALLBACK(HWND, UINT, WPARAM, LPARAM).
func winWndProc(hwnd, msg, wParam, lParam uintptr) (ret uintptr) {
	defer func() {
		if recover() != nil {
			ret = 0
		}
	}()
	switch uint32(msg) {
	case winWMDisplayChange:
		if p := winActive.Load(); p != nil {
			p.requestRefresh()
		}
	case winWMClose:
		// "End task" and similar post WM_CLOSE to every top-level window;
		// these windows must outlive such requests (the console handler
		// takes care of shutting down).
		return 0
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, msg, wParam, lParam)
	return r
}

// winStartWndThread starts a window thread whose window is made by create
// (called on that thread) and returns once the window exists.
func winStartWndThread(create func() (uintptr, error)) (*winWndThread, error) {
	if err := winRegisterWndClass(); err != nil {
		return nil, err
	}
	t := &winWndThread{}
	ready := make(chan error, 1)
	go t.loop(create, ready)
	if err := <-ready; err != nil {
		return nil, err
	}
	return t, nil
}

func (t *winWndThread) loop(create func() (uintptr, error), ready chan<- error) {
	// Never unlocked: the thread owns a window for the life of the process.
	runtime.LockOSThread()
	// Create the message queue before the thread id is published.
	_, _, _ = procPeekMessageW.Call(uintptr(unsafe.Pointer(&t.msg)), 0, winWMUser, winWMUser, winPMNoRemove)
	h, err := create()
	if err != nil {
		ready <- err
		return
	}
	t.hwnd = h
	t.tid = winCurrentThreadID()
	ready <- nil
	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&t.msg)), 0, 0, 0)
		if int32(uint32(r)) <= 0 {
			return
		}
		if t.msg.hwnd == 0 && t.msg.message == winWMAppRun {
			t.runQueued()
			continue
		}
		_, _, _ = procDispatchMessageW.Call(uintptr(unsafe.Pointer(&t.msg)))
	}
}

func (t *winWndThread) runQueued() {
	t.mu.Lock()
	reqs := t.reqs
	t.reqs = nil
	t.mu.Unlock()
	for _, r := range reqs {
		func() {
			defer func() { _ = recover() }()
			r.f()
		}()
	}
}

// post queues f to run on the window thread; functions run in order. It
// returns false if f was not queued (and will never run).
func (t *winWndThread) post(f func()) bool {
	req := &winWndReq{f}
	t.mu.Lock()
	t.reqs = append(t.reqs, req)
	t.mu.Unlock()
	if r, _, _ := procPostThreadMessageW.Call(uintptr(t.tid), winWMAppRun, 0, 0); uint32(r) != 0 {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for i, q := range t.reqs {
		if q == req {
			t.reqs = append(t.reqs[:i], t.reqs[i+1:]...)
			return false
		}
	}
	return true // already taken by a drain triggered by an earlier post
}

// call runs f on the window thread and waits up to timeout for it. f must
// not share unsynchronized state with the caller: after a timeout it still
// runs later.
func (t *winWndThread) call(f func(), timeout time.Duration) bool {
	done := make(chan struct{})
	if !t.post(func() { f(); close(done) }) {
		return false
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// winClipboardOwner returns the message-only clipboard owner window, or 0
// if it could not be created (OpenClipboard(NULL) is then used, which works
// on current Windows builds).
func winClipboardOwner() uintptr {
	winClipWndOnce.Do(func() {
		t, err := winStartWndThread(func() (uintptr, error) {
			h, _, err := procCreateWindowExW.Call(0,
				uintptr(unsafe.Pointer(winWndClassName)), uintptr(unsafe.Pointer(winWndTitle)),
				0, 0, 0, 0, 0, winHWNDMessage, 0, winHInstance, 0)
			if h == 0 {
				return 0, winCallErr("CreateWindowExW(HWND_MESSAGE)", err)
			}
			return h, nil
		})
		if err == nil {
			winClipWnd = t
		}
	})
	if winClipWnd == nil {
		return 0
	}
	return winClipWnd.hwnd
}

// winGrabWindow returns the grab window thread, or nil if it could not be
// created (grabs then work as before, without taking the foreground).
func winGrabWindow() *winWndThread {
	winGrabWndOnce.Do(func() {
		t, err := winStartWndThread(func() (uintptr, error) {
			h, _, err := procCreateWindowExW.Call(
				winWSExLayered|winWSExToolWindow|winWSExTopmost,
				uintptr(unsafe.Pointer(winWndClassName)), uintptr(unsafe.Pointer(winWndTitle)),
				winWSPopup, 0, 0, 1, 1, 0, 0, winHInstance, 0)
			if h == 0 {
				return 0, winCallErr("CreateWindowExW(grab window)", err)
			}
			// Alpha 1/255: invisible to the eye, but (unlike alpha 0) still
			// hit-testable, so input under the pinned cursor targets it.
			if r, _, err := procSetLayeredWindowAttributes.Call(h, 0, 1, winLWAAlpha); uint32(r) == 0 {
				return 0, winCallErr("SetLayeredWindowAttributes", err)
			}
			return h, nil
		})
		if err == nil {
			winGrabWnd = t
		}
	})
	return winGrabWnd
}

// winGrabPrevFG is the foreground window before our grab took it. Only the
// grab window thread touches it.
var winGrabPrevFG uintptr

// winGrabShown is set while the grab window may be visible.
var winGrabShown atomic.Bool

// winGrabActivate (grab window thread) shows the grab window under the park
// point and makes it the foreground window, remembering the previous one.
// SetForegroundWindow from a background process is normally refused; while
// our thread's input is attached to the foreground thread it is allowed.
// AttachThreadInput is refused for a higher-integrity thread, in which case
// the elevated window keeps the foreground (the caller checks).
func winGrabActivate(hwnd uintptr, x, y int32) {
	l, t, sz := winGrabWindowRect(x, y)
	winGrabShown.Store(true)
	_, _, _ = procSetWindowPos.Call(hwnd, winHWNDTopmost, uintptr(l), uintptr(t), uintptr(sz), uintptr(sz),
		winSWPNoActivate|winSWPShowWindow)
	prev, _, _ := procGetForegroundWindow.Call()
	if prev == hwnd {
		return
	}
	winGrabPrevFG = prev
	me := winCurrentThreadID()
	var fgTid uint32
	if prev != 0 {
		r, _, _ := procGetWindowThreadProcessId.Call(prev, 0)
		fgTid = uint32(r)
	}
	attached := false
	if fgTid != 0 && fgTid != me {
		r, _, _ := procAttachThreadInput.Call(uintptr(me), uintptr(fgTid), 1)
		attached = uint32(r) != 0
	}
	_, _, _ = procSetForegroundWindow.Call(hwnd)
	if attached {
		_, _, _ = procAttachThreadInput.Call(uintptr(me), uintptr(fgTid), 0)
	}
}

// winGrabMove (grab window thread) keeps the grab window under a new park
// point (display change while grabbed).
func winGrabMove(hwnd uintptr, x, y int32) {
	l, t, sz := winGrabWindowRect(x, y)
	_, _, _ = procSetWindowPos.Call(hwnd, winHWNDTopmost, uintptr(l), uintptr(t), uintptr(sz), uintptr(sz),
		winSWPNoActivate)
}

// winGrabDeactivate (grab window thread) gives the foreground back to the
// window that had it before the grab (we are the foreground process at that
// point, so this is allowed) and hides the grab window.
func winGrabDeactivate(hwnd uintptr) {
	fg, _, _ := procGetForegroundWindow.Call()
	prev := winGrabPrevFG
	winGrabPrevFG = 0
	if fg == hwnd && prev != 0 && prev != hwnd {
		if r, _, _ := procIsWindow.Call(prev); uint32(r) != 0 {
			_, _, _ = procSetForegroundWindow.Call(prev)
		}
	}
	_, _, _ = procShowWindow.Call(hwnd, winSWHide)
	winGrabShown.Store(false)
}

// winForegroundWindow returns the current foreground window (0 if none).
func winForegroundWindow() uintptr {
	h, _, _ := procGetForegroundWindow.Call()
	return h
}

var winOwnIntegrity struct {
	once  sync.Once
	rid   uint32
	known bool
}

// winForegroundElevated reports whether the process owning window h runs at
// a higher integrity level than we do (see winForegroundOutranks).
func winForegroundElevated(h uintptr) bool {
	var pid uint32
	if r, _, _ := procGetWindowThreadProcessId.Call(h, uintptr(unsafe.Pointer(&pid))); uint32(r) == 0 || pid == 0 {
		return false // window vanished
	}
	winOwnIntegrity.once.Do(func() {
		if self, err := syscall.GetCurrentProcess(); err == nil {
			winOwnIntegrity.rid, winOwnIntegrity.known = winProcessIntegrity(self)
		}
	})
	var fg uint32
	var fgKnown bool
	if ph, err := syscall.OpenProcess(winProcQueryLimInf, false, pid); err == nil {
		fg, fgKnown = winProcessIntegrity(ph)
		_ = syscall.CloseHandle(ph)
	} else if !errors.Is(err, syscall.ERROR_ACCESS_DENIED) {
		return false // e.g. the process exited: nothing to be shielded by
	}
	return winForegroundOutranks(fg, fgKnown, winOwnIntegrity.rid, winOwnIntegrity.known)
}

// winProcessIntegrity reads the mandatory integrity level of a process.
func winProcessIntegrity(ph syscall.Handle) (uint32, bool) {
	var tok syscall.Token
	if err := syscall.OpenProcessToken(ph, syscall.TOKEN_QUERY, &tok); err != nil {
		return 0, false
	}
	defer tok.Close()
	// TOKEN_MANDATORY_LABEL { SID_AND_ATTRIBUTES { PSID Sid; DWORD Attributes } }
	// followed (in the same buffer) by the SID it points to.
	var raw [16]uint64 // pointer-aligned storage
	buf := unsafe.Slice((*byte)(unsafe.Pointer(&raw[0])), len(raw)*8)
	var n uint32
	if err := syscall.GetTokenInformation(tok, winTokenIntegrity, &buf[0], uint32(len(buf)), &n); err != nil {
		return 0, false
	}
	if int(n) > len(buf) {
		return 0, false
	}
	sidAddr := *(*uintptr)(unsafe.Pointer(&buf[0]))
	off := sidAddr - uintptr(unsafe.Pointer(&buf[0])) // wraps (and is rejected) if below buf
	if sidAddr == 0 || off >= uintptr(n) {
		return 0, false
	}
	return winSIDLastSubAuthority(buf[off:n])
}
