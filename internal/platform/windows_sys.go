//go:build windows

package platform

// Raw Win32 bindings for the Windows backend: DLL procs, constants and
// structure layouts. Pure Go (no cgo): every call goes through
// syscall.LazyProc.Call.
//
// Notes on proc.Call:
//   - The returned error is ALWAYS non-nil (it is GetLastError captured after
//     the call, often ERROR_SUCCESS). Success is judged from r1 according to
//     each function's documentation; the error is only consulted on failure
//     and only for functions documented to set the last error.
//   - BOOL/int/UINT results are 32-bit; on 64-bit Windows only the low half of
//     r1 is defined, so they are always truncated with uint32(r1)/int32(r1).
//     Handles and pointers use the full r1.
//   - Arguments converted with uintptr(unsafe.Pointer(&x)) inside the call
//     expression are kept alive for the call (LazyProc.Call is
//     //go:uintptrescapes); this makes the pointee escape to the heap, so hot
//     paths pass pointers to fields of the long-lived winPlatform instead of
//     locals.

import (
	"errors"
	"fmt"
	"sync"
	"syscall"
	"unsafe"
)

var (
	// user32 and kernel32 are KnownDLLs, so loading them by bare name cannot
	// be hijacked by a DLL planted next to the executable. shcore.dll is not,
	// so it is loaded by absolute path (see winShcore).
	winUser32   = syscall.NewLazyDLL("user32.dll")
	winKernel32 = syscall.NewLazyDLL("kernel32.dll")

	procSetWindowsHookExW          = winUser32.NewProc("SetWindowsHookExW")
	procUnhookWindowsHookEx        = winUser32.NewProc("UnhookWindowsHookEx")
	procCallNextHookEx             = winUser32.NewProc("CallNextHookEx")
	procGetMessageW                = winUser32.NewProc("GetMessageW")
	procPeekMessageW               = winUser32.NewProc("PeekMessageW")
	procPostThreadMessageW         = winUser32.NewProc("PostThreadMessageW")
	procSetCursorPos               = winUser32.NewProc("SetCursorPos")
	procGetCursorPos               = winUser32.NewProc("GetCursorPos")
	procSendInput                  = winUser32.NewProc("SendInput")
	procGetSystemMetrics           = winUser32.NewProc("GetSystemMetrics")
	procEnumDisplayMonitors        = winUser32.NewProc("EnumDisplayMonitors")
	procGetMonitorInfoW            = winUser32.NewProc("GetMonitorInfoW")
	procCreateCursor               = winUser32.NewProc("CreateCursor")
	procDestroyCursor              = winUser32.NewProc("DestroyCursor")
	procSetSystemCursor            = winUser32.NewProc("SetSystemCursor")
	procSystemParametersInfoW      = winUser32.NewProc("SystemParametersInfoW")
	procOpenClipboard              = winUser32.NewProc("OpenClipboard")
	procCloseClipboard             = winUser32.NewProc("CloseClipboard")
	procEmptyClipboard             = winUser32.NewProc("EmptyClipboard")
	procGetClipboardData           = winUser32.NewProc("GetClipboardData")
	procSetClipboardData           = winUser32.NewProc("SetClipboardData")
	procIsClipboardFormatAvailable = winUser32.NewProc("IsClipboardFormatAvailable")
	procGetAsyncKeyState           = winUser32.NewProc("GetAsyncKeyState")
	procMapVirtualKeyExW           = winUser32.NewProc("MapVirtualKeyExW")
	procGetKeyboardLayout          = winUser32.NewProc("GetKeyboardLayout")
	procGetLastInputInfo           = winUser32.NewProc("GetLastInputInfo")
	procRegisterClassExW           = winUser32.NewProc("RegisterClassExW")
	procCreateWindowExW            = winUser32.NewProc("CreateWindowExW")
	procDefWindowProcW             = winUser32.NewProc("DefWindowProcW")
	procDispatchMessageW           = winUser32.NewProc("DispatchMessageW")
	procSetLayeredWindowAttributes = winUser32.NewProc("SetLayeredWindowAttributes")
	procSetWindowPos               = winUser32.NewProc("SetWindowPos")
	procShowWindow                 = winUser32.NewProc("ShowWindow")
	procIsWindow                   = winUser32.NewProc("IsWindow")
	procGetForegroundWindow        = winUser32.NewProc("GetForegroundWindow")
	procSetForegroundWindow        = winUser32.NewProc("SetForegroundWindow")
	procGetWindowThreadProcessId   = winUser32.NewProc("GetWindowThreadProcessId")
	procAttachThreadInput          = winUser32.NewProc("AttachThreadInput")

	// Optional (checked with Find before use).
	procSetProcessDpiAwarenessContext = winUser32.NewProc("SetProcessDpiAwarenessContext") // Win10 1703+
	procSetProcessDPIAware            = winUser32.NewProc("SetProcessDPIAware")            // Vista+

	procGetCurrentThreadId    = winKernel32.NewProc("GetCurrentThreadId")
	procGetModuleHandleW      = winKernel32.NewProc("GetModuleHandleW")
	procGlobalAlloc           = winKernel32.NewProc("GlobalAlloc")
	procGlobalFree            = winKernel32.NewProc("GlobalFree")
	procGlobalLock            = winKernel32.NewProc("GlobalLock")
	procGlobalUnlock          = winKernel32.NewProc("GlobalUnlock")
	procGlobalSize            = winKernel32.NewProc("GlobalSize")
	procSetConsoleCtrlHandler = winKernel32.NewProc("SetConsoleCtrlHandler")
	procGetSystemDirectoryW   = winKernel32.NewProc("GetSystemDirectoryW")
	procGetTickCount          = winKernel32.NewProc("GetTickCount")
	procSetConsoleMode        = winKernel32.NewProc("SetConsoleMode")
)

// winRequiredProcs must all resolve; New checks them up front because
// LazyProc.Call panics on a missing export.
var winRequiredProcs = [...]*syscall.LazyProc{
	procSetWindowsHookExW, procUnhookWindowsHookEx, procCallNextHookEx,
	procGetMessageW, procPeekMessageW, procPostThreadMessageW,
	procSetCursorPos, procGetCursorPos, procSendInput, procGetSystemMetrics,
	procEnumDisplayMonitors, procGetMonitorInfoW,
	procCreateCursor, procDestroyCursor, procSetSystemCursor, procSystemParametersInfoW,
	procOpenClipboard, procCloseClipboard, procEmptyClipboard,
	procGetClipboardSequenceNumber, procRegisterClipboardFormatW,
	procGetClipboardData, procSetClipboardData, procIsClipboardFormatAvailable,
	procGetCurrentThreadId, procGetModuleHandleW,
	procGlobalAlloc, procGlobalFree, procGlobalLock, procGlobalUnlock, procGlobalSize,
	procSetConsoleCtrlHandler, procGetSystemDirectoryW,
	procGetAsyncKeyState, procMapVirtualKeyExW, procGetKeyboardLayout, procGetLastInputInfo,
	procRegisterClassExW, procCreateWindowExW, procDefWindowProcW, procDispatchMessageW,
	procSetLayeredWindowAttributes, procSetWindowPos, procShowWindow, procIsWindow,
	procGetForegroundWindow, procSetForegroundWindow, procGetWindowThreadProcessId,
	procAttachThreadInput, procGetTickCount, procSetConsoleMode,
}

func winCheckProcs() error {
	for _, p := range winRequiredProcs {
		if err := p.Find(); err != nil {
			return fmt.Errorf("platform: required Windows API %s unavailable: %w", p.Name, err)
		}
	}
	return nil
}

var (
	winShcoreOnce sync.Once
	winShcoreDLL  *syscall.LazyDLL
)

// winShcore returns shcore.dll loaded by absolute path from the system
// directory, or nil if the directory cannot be determined.
func winShcore() *syscall.LazyDLL {
	winShcoreOnce.Do(func() {
		var buf [syscall.MAX_PATH + 1]uint16
		n, _, _ := procGetSystemDirectoryW.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		// Returns the length without the NUL on success, the required size
		// if the buffer is too small, 0 on failure.
		if n == 0 || n >= uintptr(len(buf)) {
			return
		}
		winShcoreDLL = syscall.NewLazyDLL(syscall.UTF16ToString(buf[:n]) + `\shcore.dll`)
	})
	return winShcoreDLL
}

// Constants (WinUser.h, WinBase.h, ShellScalingApi.h).
const (
	winWHKeyboardLL = 13
	winWHMouseLL    = 14
	winHCAction     = 0

	winWMQuit        = 0x0012
	winWMUser        = 0x0400
	winWMApp         = 0x8000
	winWMAppSyncGrab = winWMApp + 1 // hook thread: apply the desired grab state
	winWMAppRehook   = winWMApp + 2 // hook thread: reinstall both hooks
	winWMAppRun      = winWMApp + 3 // window threads: run queued functions
	winPMNoRemove    = 0x0000

	winWMClose         = 0x0010
	winWMDisplayChange = 0x007E

	// Window styles and SetWindowPos / ShowWindow / layered-window flags.
	winWSPopup         = 0x80000000
	winWSExTopmost     = 0x00000008
	winWSExToolWindow  = 0x00000080
	winWSExLayered     = 0x00080000
	winLWAAlpha        = 0x00000002
	winSWPNoActivate   = 0x0010
	winSWPShowWindow   = 0x0040
	winSWHide          = 0
	winMapVKVscToVKEx  = 3
	winTokenIntegrity  = 25     // TOKEN_INFORMATION_CLASS TokenIntegrityLevel
	winProcQueryLimInf = 0x1000 // PROCESS_QUERY_LIMITED_INFORMATION
	winStdInputHandle  = -10    // STD_INPUT_HANDLE

	// HandlerRoutine control types.
	winCtrlCEvent     = 0
	winCtrlBreakEvent = 1

	winInputMouse    = 0
	winInputKeyboard = 1

	winSMXVirtualScreen  = 76
	winSMYVirtualScreen  = 77
	winSMCXVirtualScreen = 78
	winSMCYVirtualScreen = 79

	winSPISetCursors = 0x0057

	winCFUnicodeText = 13
	winGMEMMoveable  = 0x0002
	winGMEMZeroInit  = 0x0040

	winErrorAccessDenied = 5
	// HRESULT_FROM_WIN32(ERROR_ACCESS_DENIED): SetProcessDpiAwareness's
	// "awareness already set" result.
	winEAccessDenied = 0x80070005
	// PROCESS_PER_MONITOR_DPI_AWARE for shcore!SetProcessDpiAwareness.
	winProcessPerMonitorDPIAware = 2
)

// DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 is the pseudo-handle
// ((DPI_AWARENESS_CONTEXT)-4); ^uintptr(3) is -4 in two's complement at
// either pointer width.
const winDPIContextPerMonitorV2 = ^uintptr(3)

// Special HWND values: HWND_TOPMOST ((HWND)-1) for SetWindowPos and
// HWND_MESSAGE ((HWND)-3), the parent of message-only windows.
const (
	winHWNDTopmost = ^uintptr(0)
	winHWNDMessage = ^uintptr(2)
)

// System cursor ids replaced while grabbed (OCR_* in WinUser.h).
var winOCRIDs = [...]uint32{
	32512, // OCR_NORMAL
	32513, // OCR_IBEAM
	32514, // OCR_WAIT
	32515, // OCR_CROSS
	32516, // OCR_UP
	32642, // OCR_SIZENWSE
	32643, // OCR_SIZENESW
	32644, // OCR_SIZEWE
	32645, // OCR_SIZENS
	32646, // OCR_SIZEALL
	32648, // OCR_NO
	32649, // OCR_HAND
	32650, // OCR_APPSTARTING
	32651, // OCR_HELP
}

// Structure layouts. Field types mirror the Win32 headers exactly; Go's
// layout rules (natural alignment, struct alignment = max field alignment)
// match MSVC's default packing for these types on 386, amd64 and arm64.
// The compile-time assertions below fail the build if a layout drifts.

// POINT
type winPoint struct{ x, y int32 }

// RECT
type winRECT struct{ left, top, right, bottom int32 }

// MSLLHOOKSTRUCT
type winMSLLHookStruct struct {
	pt          winPoint
	mouseData   uint32
	flags       uint32
	time        uint32
	dwExtraInfo uintptr // ULONG_PTR
}

// KBDLLHOOKSTRUCT
type winKBDLLHookStruct struct {
	vkCode      uint32
	scanCode    uint32
	flags       uint32
	time        uint32
	dwExtraInfo uintptr // ULONG_PTR
}

// MOUSEINPUT
type winMouseInput struct {
	dx          int32 // LONG
	dy          int32 // LONG
	mouseData   uint32
	dwFlags     uint32
	time        uint32
	dwExtraInfo uintptr // ULONG_PTR
}

// KEYBDINPUT
type winKeybdInput struct {
	wVk         uint16
	wScan       uint16
	dwFlags     uint32
	time        uint32
	dwExtraInfo uintptr // ULONG_PTR
}

// INPUT is { DWORD type; union { MOUSEINPUT mi; KEYBDINPUT ki; HARDWAREINPUT hi; } }.
// MOUSEINPUT is the largest member and has the union's (pointer) alignment,
// so the union is represented by an mi field; ki() reinterprets its storage.
// SendInput rejects calls whose cbSize is not sizeof(INPUT), so the size
// must be exact: 40 bytes on 64-bit, 28 on 386.
type winInput struct {
	typ uint32
	mi  winMouseInput
}

// ki returns the union viewed as KEYBDINPUT. KEYBDINPUT is smaller than
// MOUSEINPUT and has the same alignment, so it fits at the same offset.
func (in *winInput) ki() *winKeybdInput { return (*winKeybdInput)(unsafe.Pointer(&in.mi)) }

// MSG (including the trailing lPrivate DWORD of current SDKs; a larger
// buffer is harmless if the system writes less).
type winMSG struct {
	hwnd     uintptr
	message  uint32
	wParam   uintptr
	lParam   uintptr
	time     uint32
	pt       winPoint
	lPrivate uint32
}

// MONITORINFO; cbSize must be set to its size before GetMonitorInfoW.
type winMonitorInfo struct {
	cbSize    uint32
	rcMonitor winRECT
	rcWork    winRECT
	dwFlags   uint32
}

// WNDCLASSEXW
type winWndClassEx struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     uintptr
	hIcon         uintptr
	hCursor       uintptr
	hbrBackground uintptr
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       uintptr
}

// LASTINPUTINFO
type winLastInputInfo struct {
	cbSize uint32
	dwTime uint32
}

// Compile-time layout assertions. Each line indexes a one-element array with
// (actual - expected): a positive difference is a constant index out of
// range, a negative one overflows uintptr; both are compile errors. The
// winWant* values per architecture are in windows_layout64.go /
// windows_layout32.go.
var (
	_ = [1]struct{}{}[unsafe.Sizeof(winPoint{})-8]
	_ = [1]struct{}{}[unsafe.Sizeof(winRECT{})-16]
	_ = [1]struct{}{}[unsafe.Sizeof(winMonitorInfo{})-40]
	_ = [1]struct{}{}[unsafe.Offsetof(winMonitorInfo{}.rcMonitor)-4]
	_ = [1]struct{}{}[unsafe.Offsetof(winMonitorInfo{}.dwFlags)-36]

	_ = [1]struct{}{}[unsafe.Sizeof(winMSLLHookStruct{})-winWantMSLLSize]
	_ = [1]struct{}{}[unsafe.Offsetof(winMSLLHookStruct{}.mouseData)-8]
	_ = [1]struct{}{}[unsafe.Offsetof(winMSLLHookStruct{}.flags)-12]
	_ = [1]struct{}{}[unsafe.Offsetof(winMSLLHookStruct{}.dwExtraInfo)-winWantMSLLExtraOff]

	_ = [1]struct{}{}[unsafe.Sizeof(winKBDLLHookStruct{})-winWantKBDLLSize]
	_ = [1]struct{}{}[unsafe.Offsetof(winKBDLLHookStruct{}.scanCode)-4]
	_ = [1]struct{}{}[unsafe.Offsetof(winKBDLLHookStruct{}.flags)-8]
	_ = [1]struct{}{}[unsafe.Offsetof(winKBDLLHookStruct{}.dwExtraInfo)-16]

	_ = [1]struct{}{}[unsafe.Sizeof(winMouseInput{})-winWantMouseInputSize]
	_ = [1]struct{}{}[unsafe.Offsetof(winMouseInput{}.dwFlags)-12]
	_ = [1]struct{}{}[unsafe.Offsetof(winMouseInput{}.dwExtraInfo)-winWantMouseInputExtraOff]

	_ = [1]struct{}{}[unsafe.Sizeof(winKeybdInput{})-winWantKeybdInputSize]
	_ = [1]struct{}{}[unsafe.Offsetof(winKeybdInput{}.wScan)-2]
	_ = [1]struct{}{}[unsafe.Offsetof(winKeybdInput{}.dwFlags)-4]
	_ = [1]struct{}{}[unsafe.Offsetof(winKeybdInput{}.dwExtraInfo)-winWantKeybdInputExtraOff]
	_ = [1]struct{}{}[unsafe.Alignof(winKeybdInput{})-unsafe.Alignof(winMouseInput{})]

	_ = [1]struct{}{}[unsafe.Sizeof(winInput{})-winWantInputSize]
	_ = [1]struct{}{}[unsafe.Offsetof(winInput{}.mi)-winWantInputUnionOff]

	_ = [1]struct{}{}[unsafe.Sizeof(winMSG{})-winWantMSGSize]
	_ = [1]struct{}{}[unsafe.Offsetof(winMSG{}.wParam)-winWantMSGWParamOff]
	_ = [1]struct{}{}[unsafe.Offsetof(winMSG{}.pt)-winWantMSGPtOff]

	_ = [1]struct{}{}[unsafe.Sizeof(winWndClassEx{})-winWantWndClassExSize]
	_ = [1]struct{}{}[unsafe.Offsetof(winWndClassEx{}.hInstance)-winWantWndClassExHInstOff]
	_ = [1]struct{}{}[unsafe.Offsetof(winWndClassEx{}.lpszClassName)-winWantWndClassExNameOff]
	_ = [1]struct{}{}[unsafe.Sizeof(winLastInputInfo{})-8]
)

// winPtr reinterprets an address returned by Windows (hook lParam,
// GlobalLock result) as a typed pointer. The memory is owned by the system,
// not the Go heap. Going through &addr instead of unsafe.Pointer(addr) keeps
// go vet's unsafeptr check quiet about a pattern that is valid here.
func winPtr[T any](addr uintptr) *T { return *(**T)(unsafe.Pointer(&addr)) }

// winCallErr builds an error for a failed call, using the captured last
// error when one was set.
func winCallErr(name string, err error) error {
	var en syscall.Errno
	if errors.As(err, &en) && en != 0 {
		return fmt.Errorf("platform: %s: %w", name, en)
	}
	return fmt.Errorf("platform: %s failed", name)
}

func winCurrentThreadID() uint32 {
	r, _, _ := procGetCurrentThreadId.Call()
	return uint32(r)
}

func winSetCursorPos(x, y int32) error {
	// int arguments: uintptr(int32) sign-extends, and the callee reads the
	// low 32 bits, so negative coordinates (monitors left of/above the
	// primary) pass through correctly.
	r, _, err := procSetCursorPos.Call(uintptr(x), uintptr(y))
	if uint32(r) == 0 {
		return winCallErr("SetCursorPos", err)
	}
	return nil
}

func winGetCursorPos() (winPoint, error) {
	var pt winPoint
	r, _, err := procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	if uint32(r) == 0 {
		// Fails e.g. with ERROR_ACCESS_DENIED while the secure desktop is up.
		return winPoint{}, winCallErr("GetCursorPos", err)
	}
	return pt, nil
}

func winSystemMetric(index uintptr) int32 {
	r, _, _ := procGetSystemMetrics.Call(index)
	return int32(uint32(r))
}

// winVirtualScreen returns the virtual desktop's origin and size in physical
// pixels (the process is per-monitor DPI aware).
func winVirtualScreen() (x, y, w, h int32) {
	return winSystemMetric(winSMXVirtualScreen), winSystemMetric(winSMYVirtualScreen),
		winSystemMetric(winSMCXVirtualScreen), winSystemMetric(winSMCYVirtualScreen)
}
