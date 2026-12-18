//go:build windows

package platform

import (
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

var winIIDDropSource = winGUID{data1: 0x121, data4: [8]byte{0xc0, 0, 0, 0, 0, 0, 0, 0x46}}

// The default Shell source only sees input state. Our source also sees a
// cancellation recorded before the modal loop starts, so a racing left-up
// cannot turn CancelDrag or a startup timeout into a drop.
type winDragSource struct {
	vtable uintptr // IUnknown, QueryContinueDrag, GiveFeedback
	refs   atomic.Uint32
	ole    *winOLE
	drag   *winDragRequest
	pin    runtime.Pinner
}

var (
	winDragSources  sync.Map // address -> *winDragSource; roots pinned storage
	winSourceOnce   sync.Once
	winSourceVTable [5]uintptr
)

func winNewDragSource(o *winOLE, r *winDragRequest) (uintptr, func()) {
	winSourceOnce.Do(func() {
		winSourceVTable = [5]uintptr{
			syscall.NewCallback(winSourceQueryInterface),
			syscall.NewCallback(winSourceAddRef),
			syscall.NewCallback(winSourceRelease),
			syscall.NewCallback(winSourceContinue),
			syscall.NewCallback(winSourceFeedback),
		}
	})
	s := &winDragSource{vtable: uintptr(unsafe.Pointer(&winSourceVTable[0])), ole: o, drag: r}
	s.refs.Store(1)
	s.pin.Pin(s)
	addr := uintptr(unsafe.Pointer(s))
	winDragSources.Store(addr, s)
	return addr, func() { winSourceRelease(addr) }
}

func winFindSource(this uintptr) *winDragSource {
	if s, ok := winDragSources.Load(this); ok {
		return s.(*winDragSource)
	}
	return nil
}

func winSourceQueryInterface(this, iid, out uintptr) uintptr {
	if out == 0 {
		return winEPointer
	}
	*winPtr[uintptr](out) = 0
	if iid == 0 {
		return winEPointer
	}
	g := *winPtr[winGUID](iid)
	if g != winIIDUnknown && g != winIIDDropSource {
		return winENoInterface
	}
	if winSourceAddRef(this) == 0 {
		return winEUnexpected
	}
	*winPtr[uintptr](out) = this
	return 0
}

func winSourceAddRef(this uintptr) uintptr {
	s := winFindSource(this)
	if s == nil {
		return 0
	}
	for {
		n := s.refs.Load()
		if n == 0 || n == math.MaxUint32 {
			return 0
		}
		if s.refs.CompareAndSwap(n, n+1) {
			return uintptr(n + 1)
		}
	}
}

func winSourceRelease(this uintptr) uintptr {
	s := winFindSource(this)
	if s == nil {
		return 0
	}
	for {
		n := s.refs.Load()
		if n == 0 {
			return 0
		}
		if s.refs.CompareAndSwap(n, n-1) {
			if n == 1 {
				winDragSources.Delete(this)
				s.pin.Unpin()
			}
			return uintptr(n - 1)
		}
	}
}

func winSourceContinue(this, escape, keys uintptr) (hr uintptr) {
	// A callback must never unwind a Go panic through COM. Cancellation is
	// also the safe result if the source no longer exists.
	hr = winDragCancel
	defer func() {
		if recover() != nil {
			hr = winDragCancel
		}
	}()
	s := winFindSource(this)
	if s == nil {
		return hr
	}
	r := s.drag
	r.mu.Lock()
	defer r.mu.Unlock()
	hr = winDragDecision(r.cancelled || s.ole.stopping.Load(), uint32(escape) != 0, uint32(keys)&1 != 0)
	if hr == 0 && !r.live {
		s.ole.hide() // expose the destination beneath the source window
		r.live = true
		r.signal(nil)
	}
	return hr
}

func winSourceFeedback(this, effect uintptr) uintptr { return winDefaultCursors }

var _ = [1]struct{}{}[unsafe.Offsetof(winDragSource{}.vtable)]
