//go:build windows

package platform

import (
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const (
	winWSExNoActivate  = 0x08000000
	winWMTimer         = 0x0113
	winWMMouseActivate = 0x0021
	winWMEraseBkgnd    = 0x0014
	winWMOLEPoll       = winWMApp + 20
	winWMOLEStart      = winWMApp + 21
	winWMOLEStop       = winWMApp + 23
)

var (
	errWinDragTimeout   = errors.New("platform: Windows drag did not start within 1s")
	errWinDragCancelled = errors.New("platform: Windows drag cancelled")
	winOLEWindows       sync.Map // HWND -> *winOLE; roots the window's Go owner
	winOLEClassOnce     sync.Once
	winOLEClassErr      error
	winOLEClassName     = syscall.StringToUTF16Ptr("CrossdeskOLEWindow")
)

type winOLE struct {
	p            *winPlatform
	ready, done  chan struct{}
	initErr      error      // immutable after ready closes
	hwnd         uintptr    // immutable after ready closes
	sendMu       sync.Mutex // prevents posts racing DestroyWindow / HWND reuse
	windowClosed bool       // guarded by sendMu
	detector     winDropState
	active       atomic.Pointer[winDragRequest]
	stopping     atomic.Bool
	shown        bool // STA thread only
}

func (p *winPlatform) oleThread(create bool) *winOLE {
	p.oleMu.Lock()
	defer p.oleMu.Unlock()
	if p.oleClosed {
		return nil
	}
	if p.ole == nil && create {
		p.ole = &winOLE{p: p, ready: make(chan struct{}), done: make(chan struct{})}
		go p.ole.loop()
	}
	return p.ole
}

func (o *winOLE) post(msg uint32) bool {
	o.sendMu.Lock()
	defer o.sendMu.Unlock()
	return o.postLocked(msg)
}

func (o *winOLE) tryPost(msg uint32) {
	if !o.sendMu.TryLock() {
		return
	}
	defer o.sendMu.Unlock()
	o.postLocked(msg)
}

func (o *winOLE) postLocked(msg uint32) bool {
	if o.windowClosed {
		return false
	}
	select {
	case <-o.ready:
		if o.initErr != nil {
			return false
		}
	case <-o.done:
		return false
	default:
		return false
	}
	r, _, _ := procPostMessageW.Call(o.hwnd, uintptr(msg), 0, 0)
	return uint32(r) != 0
}

func (p *winPlatform) physicalLeftHeld() bool {
	if !p.physicalLeft.Load() {
		return false
	}
	// Suppression prevents the async state updating while grabbed. Else use
	// it to discard a missed release (secure desktop, hook removal, etc.).
	return p.grabbed.Load() || winAsyncKeyDown(1) // VK_LBUTTON
}

func (o *winOLE) detectorAlive() bool {
	return !o.stopping.Load() && o.detector.alive(time.Now(), o.p.physicalLeftHeld(), o.p.physicalLeftEpoch.Load())
}

func (p *winPlatform) DraggedFiles() ([]string, bool) {
	left := p.physicalLeftHeld()
	o := p.oleThread(left) // initialization is asynchronous; never wait here
	if o == nil {
		return nil, false
	}
	if o.active.Load() != nil {
		return nil, false
	}
	paths := o.detector.poll(time.Now(), left, p.physicalLeftEpoch.Load())
	o.tryPost(winWMOLEPoll) // never wait behind window destruction
	return paths, len(paths) != 0
}

func (p *winPlatform) escapeDrag() error {
	// Always send the up, even if the down was rejected by UIPI.
	down := p.InjectKey(0x29, true)
	up := p.InjectKey(0x29, false)
	return errors.Join(down, up)
}

func (p *winPlatform) CancelLocalDrag() error {
	err := p.escapeDrag()
	if o := p.oleThread(false); o != nil {
		o.detector.hide()
		o.post(winWMOLEPoll)
	}
	return err
}

func (p *winPlatform) BeginDrag(paths []string) error {
	if len(paths) == 0 {
		return errors.New("platform: drag has no files")
	}
	paths, err := winExistingPaths(paths)
	if err != nil {
		return err
	}
	parent := filepath.Dir(paths[0])
	for _, path := range paths {
		if !strings.EqualFold(filepath.Dir(path), parent) {
			return errors.New("platform: drag paths must share one parent directory")
		}
		// ILCreateFromPathW's documented limit includes its terminating NUL.
		u, _ := syscall.UTF16FromString(path)
		if len(u) > syscall.MAX_PATH {
			return fmt.Errorf("platform: drag path exceeds ILCreateFromPathW MAX_PATH: %q", path)
		}
	}
	o := p.oleThread(true)
	if o == nil {
		return errors.New("platform: BeginDrag after Close")
	}
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-o.ready:
		if o.initErr != nil {
			return o.initErr
		}
	case <-timer.C:
		return errWinDragTimeout
	}
	select {
	case <-o.done:
		return errors.New("platform: OLE thread stopped")
	default:
	}
	r := &winDragRequest{paths: paths, started: make(chan error, 1)}
	if !o.active.CompareAndSwap(nil, r) {
		return errors.New("platform: another Windows drag is active")
	}
	if o.stopping.Load() || !o.post(winWMOLEStart) {
		o.active.CompareAndSwap(r, nil)
		return errors.New("platform: cannot queue Windows drag")
	}
	select {
	case err := <-r.started:
		return err
	case <-o.done:
		return errors.New("platform: OLE thread stopped")
	case <-timer.C:
		_ = o.cancel(r)
		return errWinDragTimeout
	}
}

func (p *winPlatform) releaseDragButton() error {
	p.injMu.Lock()
	defer p.injMu.Unlock()
	if !p.btnDown[BtnLeft] {
		return nil
	}
	p.inbuf[0] = winInput{typ: winInputMouse, mi: winMouseInput{dwFlags: winMouseEventFLeftUp}}
	if err := p.sendInputLocked(1); err != nil {
		return err
	}
	p.btnDown[BtnLeft] = false
	return nil
}

func (o *winOLE) cancel(r *winDragRequest) error {
	r.mu.Lock()
	if o.active.Load() != r {
		r.mu.Unlock()
		return nil
	}
	r.cancelled = true
	err := errors.Join(o.p.escapeDrag(), o.p.releaseDragButton())
	r.mu.Unlock()
	r.signal(errWinDragCancelled)
	o.post(winWMOLEPoll) // window messages are also dispatched by the modal loop
	return err
}

func (p *winPlatform) CancelDrag() error {
	o := p.oleThread(false)
	if o == nil {
		return nil
	}
	if r := o.active.Load(); r != nil {
		return o.cancel(r)
	}
	return nil
}

func (p *winPlatform) closeOLE() error {
	p.oleMu.Lock()
	p.oleClosed = true
	o := p.ole
	p.oleMu.Unlock()
	if o == nil {
		return nil
	}
	o.stopping.Store(true)
	o.detector.hide()
	var err error
	if r := o.active.Load(); r != nil {
		err = o.cancel(r)
	}
	o.post(winWMOLEStop)
	select {
	case <-o.done:
		return err
	case <-time.After(2 * time.Second):
		return errors.Join(err, errors.New("platform: OLE shutdown timed out"))
	}
}

func winRegisterOLEClass() error {
	winOLEClassOnce.Do(func() {
		// DefWindowProc paints this brush into the redirected layered surface.
		// Alpha 1 alone does not paint a surface that has never been erased.
		wc := winWndClassEx{cbSize: uint32(unsafe.Sizeof(winWndClassEx{})), lpfnWndProc: syscall.NewCallback(winOLEWndProc), hInstance: winHInstance, hbrBackground: 6 /* COLOR_WINDOW + 1 */, lpszClassName: winOLEClassName}
		if r, _, err := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); uint16(r) == 0 {
			winOLEClassErr = winCallErr("RegisterClassExW(OLE)", err)
		}
	})
	return winOLEClassErr
}

func (o *winOLE) loop() {
	runtime.LockOSThread() // returning retires this apartment's OS thread
	defer close(o.done)
	ready := false
	defer func() {
		if !ready {
			close(o.ready)
		}
	}()
	if o.initErr = winOLEInitProcs(); o.initErr != nil {
		return
	}
	hr, _, _ := procOleInitialize.Call(0)
	if o.initErr = winHRESULT("OleInitialize", hr); o.initErr != nil {
		return
	}
	defer procOleUninitialize.Call() // S_OK and S_FALSE both require this
	if o.initErr = winRegisterOLEClass(); o.initErr != nil {
		return
	}
	winInitDropCallbacks()
	h, _, err := procCreateWindowExW.Call(winWSExToolWindow|winWSExTopmost|winWSExLayered|winWSExNoActivate,
		uintptr(unsafe.Pointer(winOLEClassName)), uintptr(unsafe.Pointer(winWndTitle)), winWSPopup, 0, 0, 48, 48, 0, 0, winHInstance, 0)
	if h == 0 {
		o.initErr = winCallErr("CreateWindowExW(OLE)", err)
		return
	}
	o.hwnd = h
	winOLEWindows.Store(h, o)
	defer func() {
		o.sendMu.Lock()
		o.windowClosed = true
		procDestroyWindow.Call(h)
		winOLEWindows.Delete(h)
		o.sendMu.Unlock()
	}()
	if r, _, err := procSetLayeredWindowAttributes.Call(h, 0, 1, winLWAAlpha); uint32(r) == 0 {
		o.initErr = winCallErr("SetLayeredWindowAttributes(OLE)", err)
		return
	}
	target := &winDropTarget{vtable: uintptr(unsafe.Pointer(&winDropVTable[0])), ole: o}
	target.refs.Store(1)
	target.pin.Pin(target)
	this := uintptr(unsafe.Pointer(target))
	winDropTargets.Store(this, target)
	defer winDropRelease(this) // our reference; RegisterDragDrop owns another
	hr, _, _ = procRegisterDragDrop.Call(h, this)
	if o.initErr = winHRESULT("RegisterDragDrop", hr); o.initErr != nil {
		return
	}
	defer procRevokeDragDrop.Call(h)
	if r, _, err := procSetTimer.Call(h, 1, 50, 0); r == 0 {
		o.initErr = winCallErr("SetTimer(OLE)", err)
		return
	}
	defer procKillTimer.Call(h, 1)
	ready = true
	close(o.ready)
	// Check requests recorded during initialization before awaiting messages.
	o.poll()
	var msg winMSG
	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(uint32(r)) <= 0 {
			break
		}
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}
	o.stopping.Store(true)
	if r := o.active.Swap(nil); r != nil {
		r.signal(errors.New("platform: OLE message loop stopped"))
		_ = o.p.releaseDragButton()
	}
}

func winOLEWndProc(hwnd, msg, wParam, lParam uintptr) (ret uintptr) {
	defer func() {
		if recover() != nil {
			ret = 0
		}
	}()
	if v, ok := winOLEWindows.Load(hwnd); ok {
		o := v.(*winOLE)
		switch uint32(msg) {
		case winWMOLEPoll, winWMTimer:
			o.poll()
			return 0
		case winWMOLEStart:
			o.start()
			return 0
		case winWMLButtonDown:
			// A physical click on the detector must not start a pending drag.
			extra, _, _ := procGetMessageExtraInfo.Call()
			if extra == winInjectMagic {
				o.drag()
			}
			return 0
		case winWMOLEStop:
			o.stopping.Store(true)
			o.poll()
			return 0
		case winWMMouseActivate:
			return 3 // MA_NOACTIVATE: deliver the click without stealing focus
		case winWMEraseBkgnd:
			// Let DefWindowProc paint the class brush. Claiming an erase
			// without painting leaves the layered hit-test surface undefined.
		case winWMClose:
			return 0 // lifecycle belongs to Platform.Close
		}
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, msg, wParam, lParam)
	return r
}

func (o *winOLE) hide() {
	if o.shown {
		procShowWindow.Call(o.hwnd, winSWHide)
		o.shown = false
	}
}

func (o *winOLE) show() error {
	pt, err := winGetCursorPos()
	if err != nil {
		return err
	}
	r, _, err := procSetWindowPos.Call(o.hwnd, winHWNDTopmost, uintptr(pt.x-24), uintptr(pt.y-24), 48, 48, winSWPNoActivate|winSWPShowWindow)
	if uint32(r) == 0 {
		return winCallErr("SetWindowPos(OLE)", err)
	}
	o.shown = true
	return nil
}

func (o *winOLE) poll() {
	if r := o.active.Load(); r != nil {
		cancelled, pending := r.abortPending(o.stopping.Load())
		if cancelled {
			o.hide()
			if pending {
				o.finish(r, errWinDragCancelled)
			}
		}
		return
	}
	if o.stopping.Load() {
		o.detector.hide()
		o.hide()
		procPostQuitMessage.Call(0)
		return
	}
	if o.detectorAlive() {
		if err := o.show(); err != nil {
			o.detector.hide()
			o.hide()
		}
	} else {
		o.hide()
	}
}

func (o *winOLE) finish(r *winDragRequest, err error) {
	o.hide()
	r.mu.Lock()
	if releaseErr := o.p.releaseDragButton(); releaseErr != nil {
		err = errors.Join(err, releaseErr)
	}
	if err == nil && !r.live {
		err = errors.New("platform: Windows drag ended before startup confirmation")
	}
	o.active.CompareAndSwap(r, nil)
	r.signal(err)
	r.mu.Unlock()
	// Platform has no asynchronous drag-completion/error callback. Startup
	// errors return from BeginDrag; failures after confirmation must be logged.
	if r.live && err != nil {
		log.Printf("Crossdesk Windows drag: %v", err)
	}
	if o.stopping.Load() {
		procPostQuitMessage.Call(0)
	}
}

func (o *winOLE) start() {
	r := o.active.Load()
	if r == nil || r.armed || r.entered {
		return
	}
	o.detector.hide()
	r.mu.Lock()
	if r.cancelled || o.stopping.Load() {
		r.mu.Unlock()
		o.finish(r, errWinDragCancelled)
		return
	}
	err := o.show()
	if err == nil {
		r.armed = true
		err = o.p.InjectButton(BtnLeft, true)
	}
	r.mu.Unlock()
	if err != nil {
		o.finish(r, err)
	}
}

func (o *winOLE) drag() {
	r := o.active.Load()
	if r == nil || !r.armed || r.entered {
		return
	}
	r.mu.Lock()
	cancelled := r.cancelled || o.stopping.Load()
	r.mu.Unlock()
	if cancelled {
		o.finish(r, errWinDragCancelled)
		return
	}
	// Shell setup may pump messages too. From here only this call may finish
	// the request; a reentrant timer must not clear it and admit another drag.
	r.entered = true
	obj, cleanup, err := winShellDataObject(r.paths)
	if err != nil {
		o.finish(r, err)
		return
	}
	defer cleanup()
	r.mu.Lock()
	cancelled = r.cancelled || o.stopping.Load()
	r.mu.Unlock()
	if cancelled {
		o.finish(r, errWinDragCancelled)
		return
	}
	source, releaseSource := winNewDragSource(o, r)
	defer releaseSource()
	// QueryContinueDrag confirms startup from inside OLE and observes durable
	// cancellation. A posted message can run during Shell setup, before the
	// drag loop, and transient injected Escape can be consumed before entry.
	var effect uint32
	hr, _, _ := winShell.doDragDrop.Call(o.hwnd, obj, source, 1, uintptr(unsafe.Pointer(&effect)))
	o.finish(r, winHRESULT("SHDoDragDrop", hr))
}

func winShellDataObject(paths []string) (uintptr, func(), error) {
	var pidls []uintptr
	var obj uintptr
	cleanup := func() {
		winReleaseCOM(obj)
		for _, pidl := range pidls {
			winShell.freePIDL.Call(pidl)
		}
	}
	create := func(path string) (uintptr, error) {
		u, err := syscall.UTF16FromString(path)
		if err != nil {
			return 0, err
		}
		pidl, _, _ := winShell.createPIDL.Call(uintptr(unsafe.Pointer(&u[0])))
		if pidl == 0 {
			return 0, fmt.Errorf("platform: ILCreateFromPathW failed for %q", path)
		}
		pidls = append(pidls, pidl)
		return pidl, nil
	}
	folder, err := create(filepath.Dir(paths[0]))
	if err != nil {
		cleanup()
		return 0, nil, err
	}
	children := make([]uintptr, 0, len(paths))
	for _, path := range paths {
		pidl, err := create(path)
		if err != nil {
			cleanup()
			return 0, nil, err
		}
		child, _, _ := winShell.lastID.Call(pidl)
		if child == 0 || *winPtr[uint16](child) == 0 {
			cleanup()
			return 0, nil, errors.New("platform: ILFindLastID failed")
		}
		children = append(children, child) // borrowed pointer into retained PIDL
	}
	hr, _, _ := winShell.createDataObject.Call(folder, uintptr(len(children)), uintptr(unsafe.Pointer(&children[0])), 0, uintptr(unsafe.Pointer(&winIIDDataObject)), uintptr(unsafe.Pointer(&obj)))
	if err := winHRESULT("SHCreateDataObject", hr); err != nil {
		cleanup()
		return 0, nil, err
	}
	if obj == 0 {
		cleanup()
		return 0, nil, errors.New("platform: SHCreateDataObject returned nil")
	}
	return obj, cleanup, nil
}
