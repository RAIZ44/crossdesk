//go:build windows

package platform

import (
	"fmt"
	"sync"
	"syscall"
	"unsafe"
)

var winShell struct {
	sync.Once
	dragQueryFile, createDataObject, doDragDrop, createPIDL, lastID, freePIDL *syscall.LazyProc
	err                                                                       error
}

// Shell32 is loaded by absolute system path rather than the process DLL
// search path. This also prevents a DLL beside a received file being loaded.
func winSystemDLL(name string) (*syscall.LazyDLL, error) {
	var buf [syscall.MAX_PATH + 1]uint16
	r, _, err := procGetSystemDirectoryW.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	n := uint32(r) // UINT: upper register bits are not part of the result
	if n == 0 || n >= uint32(len(buf)) {
		return nil, winCallErr("GetSystemDirectoryW", err)
	}
	return syscall.NewLazyDLL(syscall.UTF16ToString(buf[:n]) + `\` + name), nil
}

func winShellInit() error {
	winShell.Do(func() {
		dll, err := winSystemDLL("shell32.dll")
		if err != nil {
			winShell.err = err
			return
		}
		winShell.dragQueryFile = dll.NewProc("DragQueryFileW")
		winShell.createDataObject = dll.NewProc("SHCreateDataObject")
		winShell.doDragDrop = dll.NewProc("SHDoDragDrop")
		winShell.createPIDL = dll.NewProc("ILCreateFromPathW")
		winShell.lastID = dll.NewProc("ILFindLastID")
		winShell.freePIDL = dll.NewProc("ILFree")
		for _, p := range []*syscall.LazyProc{winShell.dragQueryFile, winShell.createDataObject, winShell.doDragDrop, winShell.createPIDL, winShell.lastID, winShell.freePIDL} {
			if err := p.Find(); err != nil {
				winShell.err = fmt.Errorf("platform: %s: %w", p.Name, err)
				return
			}
		}
	})
	return winShell.err
}

var (
	winOLEOnce                                                                                             sync.Once
	winOLEErr                                                                                              error
	procOleInitialize, procOleUninitialize, procRegisterDragDrop, procRevokeDragDrop, procReleaseStgMedium *syscall.LazyProc
	procPostMessageW                                                                                       = winUser32.NewProc("PostMessageW")
	procDestroyWindow                                                                                      = winUser32.NewProc("DestroyWindow")
	procSetTimer                                                                                           = winUser32.NewProc("SetTimer")
	procKillTimer                                                                                          = winUser32.NewProc("KillTimer")
	procPostQuitMessage                                                                                    = winUser32.NewProc("PostQuitMessage")
)

func winOLEInitProcs() error {
	winOLEOnce.Do(func() {
		if err := winShellInit(); err != nil {
			winOLEErr = err
			return
		}
		dll, err := winSystemDLL("ole32.dll")
		if err != nil {
			winOLEErr = err
			return
		}
		procOleInitialize = dll.NewProc("OleInitialize")
		procOleUninitialize = dll.NewProc("OleUninitialize")
		procRegisterDragDrop = dll.NewProc("RegisterDragDrop")
		procRevokeDragDrop = dll.NewProc("RevokeDragDrop")
		procReleaseStgMedium = dll.NewProc("ReleaseStgMedium")
		for _, p := range []*syscall.LazyProc{procOleInitialize, procOleUninitialize, procRegisterDragDrop, procRevokeDragDrop, procReleaseStgMedium, procPostMessageW, procDestroyWindow, procSetTimer, procKillTimer, procPostQuitMessage, procGetMessageExtraInfo} {
			if err := p.Find(); err != nil {
				winOLEErr = fmt.Errorf("platform: %s: %w", p.Name, err)
				return
			}
		}
	})
	return winOLEErr
}

var procGetMessageExtraInfo = winUser32.NewProc("GetMessageExtraInfo")

type winGUID struct {
	data1        uint32
	data2, data3 uint16
	data4        [8]byte
}

var (
	winIIDUnknown    = winGUID{data4: [8]byte{0xc0, 0, 0, 0, 0, 0, 0, 0x46}}
	winIIDDropTarget = winGUID{data1: 0x122, data4: [8]byte{0xc0, 0, 0, 0, 0, 0, 0, 0x46}}
	winIIDDataObject = winGUID{data1: 0x10e, data4: [8]byte{0xc0, 0, 0, 0, 0, 0, 0, 0x46}}
)

type winFormatEtc struct {
	format uint16 // CLIPFORMAT is WORD, not DWORD
	device uintptr
	aspect uint32
	index  int32
	tymed  uint32
}

type winStgMedium struct {
	tymed   uint32
	hglobal uintptr // union: every STGMEDIUM alternative is pointer-sized
	release uintptr // IUnknown *pUnkForRelease; ReleaseStgMedium honors it
}

const winPointerSize = unsafe.Sizeof(uintptr(0))

var (
	_ = [1]struct{}{}[unsafe.Sizeof(winGUID{})-16]
	_ = [1]struct{}{}[unsafe.Sizeof(winFormatEtc{})-(8+3*winPointerSize)]
	_ = [1]struct{}{}[unsafe.Offsetof(winFormatEtc{}.device)-winPointerSize]
	_ = [1]struct{}{}[unsafe.Offsetof(winFormatEtc{}.aspect)-2*winPointerSize]
	_ = [1]struct{}{}[unsafe.Offsetof(winFormatEtc{}.index)-(2*winPointerSize+4)]
	_ = [1]struct{}{}[unsafe.Offsetof(winFormatEtc{}.tymed)-(2*winPointerSize+8)]
	_ = [1]struct{}{}[unsafe.Sizeof(winStgMedium{})-3*winPointerSize]
	_ = [1]struct{}{}[unsafe.Offsetof(winStgMedium{}.hglobal)-winPointerSize]
	_ = [1]struct{}{}[unsafe.Offsetof(winStgMedium{}.release)-2*winPointerSize]
)

func winHRESULT(name string, hr uintptr) error {
	if int32(uint32(hr)) < 0 {
		return fmt.Errorf("platform: %s: HRESULT 0x%08x", name, uint32(hr))
	}
	return nil
}

// IUnknown precedes the interface's methods: QueryInterface=0, AddRef=1,
// Release=2. IDataObject::GetData is slot 3. No interface pointer escapes STA.
func winCOMMethod(obj uintptr, slot int) uintptr {
	vt := *winPtr[uintptr](obj)
	return unsafe.Slice(winPtr[uintptr](vt), slot+1)[slot]
}

func winReleaseCOM(obj uintptr) {
	if obj != 0 {
		syscall.SyscallN(winCOMMethod(obj, 2), obj)
	}
}

func winDataObjectFiles(obj uintptr) ([]string, error) {
	format := winFormatEtc{format: winCFHDROP, aspect: 1, index: -1, tymed: 1} // DVASPECT_CONTENT, TYMED_HGLOBAL
	var medium winStgMedium
	hr, _, _ := syscall.SyscallN(winCOMMethod(obj, 3), obj, uintptr(unsafe.Pointer(&format)), uintptr(unsafe.Pointer(&medium)))
	if err := winHRESULT("IDataObject::GetData(CF_HDROP)", hr); err != nil {
		return nil, err
	}
	// Exactly one ReleaseStgMedium for a successful GetData. Never GlobalFree
	// the union member: pUnkForRelease may own it through a custom releaser.
	defer procReleaseStgMedium.Call(uintptr(unsafe.Pointer(&medium)))
	if medium.tymed != 1 || medium.hglobal == 0 {
		return nil, fmt.Errorf("platform: CF_HDROP returned invalid STGMEDIUM")
	}
	return winQueryFiles(medium.hglobal)
}
