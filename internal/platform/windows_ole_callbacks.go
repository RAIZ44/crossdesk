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

const (
	winEPointer     = 0x80004003
	winENoInterface = 0x80004002
	winEUnexpected  = 0x8000ffff
)

// COM retains this address across calls. The registry roots its Go storage
// until the last Release, and Pinner makes that address explicitly stable.
// The vtable is process-global; NewCallback trampolines are allocated once.
type winDropTarget struct {
	vtable uintptr // must be first
	refs   atomic.Uint32
	ole    *winOLE
	pin    runtime.Pinner
}

var (
	winDropTargets       sync.Map // interface address -> *winDropTarget
	winDropCallbacksOnce sync.Once
	winDropVTable        [7]uintptr
)

func winInitDropCallbacks() {
	winDropCallbacksOnce.Do(func() {
		winDropVTable = [7]uintptr{
			syscall.NewCallback(winDropQueryInterface),
			syscall.NewCallback(winDropAddRef),
			syscall.NewCallback(winDropRelease),
			winDropEnterCallback(), winDropOverCallback(),
			syscall.NewCallback(winDropLeave), winDropDropCallback(),
		}
	})
}

func winFindTarget(this uintptr) *winDropTarget {
	if target, ok := winDropTargets.Load(this); ok {
		return target.(*winDropTarget)
	}
	return nil
}

func winDropQueryInterface(this, iid, out uintptr) uintptr {
	if out == 0 {
		return winEPointer
	}
	*winPtr[uintptr](out) = 0
	if iid == 0 {
		return winEPointer
	}
	g := *winPtr[winGUID](iid)
	if g != winIIDUnknown && g != winIIDDropTarget {
		return winENoInterface
	}
	if winDropAddRef(this) == 0 {
		return winEUnexpected
	}
	*winPtr[uintptr](out) = this
	return 0
}

func winDropAddRef(this uintptr) uintptr {
	target := winFindTarget(this)
	if target == nil {
		return 0
	}
	for {
		n := target.refs.Load()
		if n == 0 || n == math.MaxUint32 {
			return 0
		}
		if target.refs.CompareAndSwap(n, n+1) {
			return uintptr(n + 1)
		}
	}
}

func winDropRelease(this uintptr) uintptr {
	target := winFindTarget(this)
	if target == nil {
		return 0
	}
	for {
		n := target.refs.Load()
		if n == 0 {
			return 0
		}
		if target.refs.CompareAndSwap(n, n-1) {
			if n == 1 {
				winDropTargets.Delete(this)
				target.pin.Unpin()
			}
			return uintptr(n - 1)
		}
	}
}

func winDropEnter(this, data, keys, effect uintptr) (hr uintptr) {
	if effect == 0 {
		return winEPointer
	}
	*winPtr[uint32](effect) = 0 // detector never accepts or moves local files
	defer func() {
		if recover() != nil {
			hr = winEUnexpected
		}
	}()
	target := winFindTarget(this)
	if target == nil || data == 0 {
		return winEUnexpected
	}
	target.ole.detector.leave()
	epoch := target.ole.p.physicalLeftEpoch.Load()
	if target.ole.active.Load() == nil && uint32(keys)&1 != 0 && target.ole.detectorAlive() {
		if paths, err := winDataObjectFiles(data); err == nil {
			// GetData may call another process and pump messages. A release,
			// another press, or detector expiry can occur before it returns.
			if target.ole.detectorAlive() {
				target.ole.detector.enter(paths, epoch)
			}
		}
	}
	return 0
}

func winDropOver(this, keys, effect uintptr) uintptr {
	if effect == 0 {
		return winEPointer
	}
	*winPtr[uint32](effect) = 0
	if target := winFindTarget(this); target != nil && uint32(keys)&1 == 0 {
		target.ole.detector.leave()
	}
	return 0
}

func winDropLeave(this uintptr) uintptr {
	if target := winFindTarget(this); target != nil {
		target.ole.detector.leave()
	}
	return 0
}

func winDropDrop(this, data, keys, effect uintptr) uintptr {
	if effect == 0 {
		return winEPointer
	}
	*winPtr[uint32](effect) = 0
	return winDropLeave(this)
}

var _ = [1]struct{}{}[unsafe.Offsetof(winDropTarget{}.vtable)]
