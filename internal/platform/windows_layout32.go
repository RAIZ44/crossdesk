//go:build windows && (386 || arm)

package platform

// Expected Win32 structure layouts on 32-bit Windows (ULONG_PTR, WPARAM,
// LPARAM and handles are 4 bytes; nothing needs padding). Checked at compile
// time in windows_sys.go.
const (
	winWantMSLLSize           = 24
	winWantMSLLExtraOff       = 20
	winWantKBDLLSize          = 20
	winWantMouseInputSize     = 24
	winWantMouseInputExtraOff = 20
	winWantKeybdInputSize     = 16
	winWantKeybdInputExtraOff = 12
	winWantInputSize          = 28
	winWantInputUnionOff      = 4
	winWantMSGSize            = 32 // 28 + lPrivate
	winWantMSGWParamOff       = 8
	winWantMSGPtOff           = 20
	winWantWndClassExSize     = 48
	winWantWndClassExHInstOff = 20
	winWantWndClassExNameOff  = 40
)
