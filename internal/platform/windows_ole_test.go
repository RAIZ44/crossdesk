//go:build windows

package platform

import (
	"runtime"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

func TestWinCOMLayouts(t *testing.T) {
	ptr := unsafe.Sizeof(uintptr(0))
	for _, c := range []struct {
		name      string
		got, want uintptr
	}{
		{"GUID", unsafe.Sizeof(winGUID{}), 16},
		{"FORMATETC", unsafe.Sizeof(winFormatEtc{}), 8 + 3*ptr},
		{"FORMATETC.ptd", unsafe.Offsetof(winFormatEtc{}.device), ptr},
		{"FORMATETC.dwAspect", unsafe.Offsetof(winFormatEtc{}.aspect), 2 * ptr},
		{"STGMEDIUM", unsafe.Sizeof(winStgMedium{}), 3 * ptr},
		{"STGMEDIUM.union", unsafe.Offsetof(winStgMedium{}.hglobal), ptr},
		{"STGMEDIUM.pUnkForRelease", unsafe.Offsetof(winStgMedium{}.release), 2 * ptr},
	} {
		if c.got != c.want {
			t.Errorf("%s=%d want %d", c.name, c.got, c.want)
		}
	}
}

// Exercise the actual native callback ABI when run on Windows, including
// stdcall stack cleanup on 386. No interactive desktop or OLE is required.
func TestWinDropCallbackABI(t *testing.T) {
	winInitDropCallbacks()
	o := &winOLE{}
	target := &winDropTarget{vtable: uintptr(unsafe.Pointer(&winDropVTable[0])), ole: o}
	target.refs.Store(1)
	target.pin.Pin(target)
	this := uintptr(unsafe.Pointer(target))
	winDropTargets.Store(this, target)
	defer func() {
		for target.refs.Load() > 0 {
			winDropRelease(this)
		}
	}()
	call := func(slot int, args ...uintptr) uintptr {
		hr, _, _ := syscall.SyscallN(winDropVTable[slot], append([]uintptr{this}, args...)...)
		return uintptr(uint32(hr))
	}
	var out uintptr
	var pin runtime.Pinner
	pin.Pin(&out) // pointer arguments below cross the helper's uintptr slice
	defer pin.Unpin()
	for _, iid := range []*winGUID{&winIIDUnknown, &winIIDDropTarget} {
		if hr := call(0, uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(&out))); hr != 0 || out != this {
			t.Fatalf("QueryInterface: %#x %#x", hr, out)
		}
		if call(2) != 1 {
			t.Fatal("QueryInterface did not AddRef")
		}
	}
	if hr := call(0, uintptr(unsafe.Pointer(&winIIDDataObject)), uintptr(unsafe.Pointer(&out))); hr != winENoInterface || out != 0 {
		t.Fatal("unsupported QueryInterface")
	}
	if call(1) != 2 || call(2) != 1 {
		t.Fatal("AddRef/Release")
	}
	var effect uint32 = 0xdeadbeef
	pin.Pin(&effect)
	point := uint64(0x12345678ffffffef) // by-value POINTL{x:-17,y:0x12345678}
	pointArgs := []uintptr{uintptr(point)}
	if unsafe.Sizeof(uintptr(0)) == 4 {
		pointArgs = []uintptr{uintptr(uint32(point)), uintptr(uint32(point >> 32))}
	}
	args := append([]uintptr{0, 1}, pointArgs...)
	args = append(args, uintptr(unsafe.Pointer(&effect)))
	if hr := call(3, args...); hr != winEUnexpected || effect != 0 {
		t.Fatalf("DragEnter ABI: %#x effect=%#x", hr, effect)
	}
	o.detector.poll(time.Now(), true, 1)
	o.detector.enter([]string{`C:\test`}, 1)
	effect = 0xdeadbeef
	args = append([]uintptr{0}, pointArgs...)
	args = append(args, uintptr(unsafe.Pointer(&effect)))
	if hr := call(4, args...); hr != 0 || effect != 0 {
		t.Fatalf("DragOver ABI: %#x effect=%#x", hr, effect)
	}
	if got := o.detector.poll(time.Now(), true, 1); len(got) != 0 {
		t.Fatal("DragOver without left retained files")
	}
	effect = 0xdeadbeef
	args = append([]uintptr{0, 0}, pointArgs...)
	args = append(args, uintptr(unsafe.Pointer(&effect)))
	if hr := call(6, args...); hr != 0 || effect != 0 {
		t.Fatalf("Drop ABI: %#x effect=%#x", hr, effect)
	}
	if hr := call(5); hr != 0 {
		t.Fatal("DragLeave")
	}
}

func TestWinDragSourceCallbackABI(t *testing.T) {
	o := &winOLE{}
	r := &winDragRequest{started: make(chan error, 1)}
	this, release := winNewDragSource(o, r)
	defer release()
	call := func(slot int, args ...uintptr) uintptr {
		hr, _, _ := syscall.SyscallN(winSourceVTable[slot], append([]uintptr{this}, args...)...)
		return uintptr(uint32(hr))
	}
	var out uintptr
	var pin runtime.Pinner
	pin.Pin(&out)
	defer pin.Unpin()
	for _, iid := range []*winGUID{&winIIDUnknown, &winIIDDropSource} {
		if hr := call(0, uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(&out))); hr != 0 || out != this {
			t.Fatalf("QueryInterface: %#x %#x", hr, out)
		}
		if call(2) != 1 {
			t.Fatal("QueryInterface did not AddRef")
		}
	}
	if hr := call(0, uintptr(unsafe.Pointer(&winIIDDataObject)), uintptr(unsafe.Pointer(&out))); hr != winENoInterface || out != 0 {
		t.Fatal("unsupported QueryInterface")
	}
	if call(1) != 2 || call(2) != 1 {
		t.Fatal("AddRef/Release")
	}
	runtime.GC() // COM's uintptr address must survive GC between callbacks
	if got := call(3, 0, 1); got != 0 || !r.live {
		t.Fatalf("startup: %#x live=%v", got, r.live)
	}
	if err := <-r.started; err != nil {
		t.Fatal(err)
	}
	if got := call(4, 0); got != winDefaultCursors {
		t.Fatalf("GiveFeedback: %#x", got)
	}
	if got := call(3, 0, 0); got != winDragDrop {
		t.Fatalf("release: %#x", got)
	}
	if got := call(3, 1, 0); got != winDragCancel {
		t.Fatalf("Escape/release: %#x", got)
	}
	r.mu.Lock()
	r.cancelled = true
	r.mu.Unlock()
	if got := call(3, 0, 0); got != winDragCancel {
		t.Fatalf("cancel/release: %#x", got)
	}
}
