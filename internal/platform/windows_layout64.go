//go:build windows && (amd64 || arm64)

package platform

// Expected Win32 structure layouts on 64-bit Windows (LLP64: ULONG_PTR,
// WPARAM, LPARAM and handles are 8 bytes with 8-byte alignment). Checked at
// compile time in windows_sys.go.
const (
	winWantMSLLSize           = 32 // POINT(8) + 3*DWORD(12) + pad(4) + ULONG_PTR(8)
	winWantMSLLExtraOff       = 24
	winWantKBDLLSize          = 24 // 4*DWORD(16) + ULONG_PTR(8)
	winWantMouseInputSize     = 32 // 2*LONG + 3*DWORD (20) + pad(4) + ULONG_PTR(8)
	winWantMouseInputExtraOff = 24
	winWantKeybdInputSize     = 24 // 2*WORD + 2*DWORD (12) + pad(4) + ULONG_PTR(8)
	winWantKeybdInputExtraOff = 16
	winWantInputSize          = 40 // DWORD + pad(4) + union(32)
	winWantInputUnionOff      = 8
	winWantMSGSize            = 48
	winWantMSGWParamOff       = 16
	winWantMSGPtOff           = 36
	winWantWndClassExSize     = 80 // 2*UINT + WNDPROC(8) + 2*int + 7 pointer-sized
	winWantWndClassExHInstOff = 24
	winWantWndClassExNameOff  = 64
)
