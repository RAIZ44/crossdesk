// Package keymap translates between native key codes and USB HID usages.
//
// Crossdesk sends every key over the wire as a USB HID usage ID on the
// Keyboard/Keypad page (0x07). Each platform translates its native codes to
// HID on capture and from HID on injection:
//
//   - macOS: virtual keycodes (kVK_* from HIToolbox/Events.h), as found in
//     kCGKeyboardEventKeycode.
//   - Windows: PS/2 Scan Code Set 1 make codes as reported in
//     KBDLLHOOKSTRUCT.scanCode, plus the LLKHF_EXTENDED (E0 prefix) flag.
//
// All codes identify physical key positions, not characters, so the
// receiving OS applies its own keyboard layout.
//
// The package is pure Go with no build tags. All lookups are constant-time
// array indexing with no allocation, so they are safe to call from capture
// hooks. Tables are built once at package initialization.
//
// Each OS has a primary table that is bijective (lookups in both directions
// are exact inverses). A few additional one-way aliases exist for codes that
// have no exact counterpart; they never shadow a primary entry and are
// documented next to their tables (macHIDAliases, winScanAliases,
// winHIDAliases).
package keymap

// none marks an empty slot in the native-code tables (0 is a valid kVK).
const none = 0xFFFF

type winCode struct {
	scan uint8
	ext  bool
	ok   bool
}

var (
	macToHIDTab     [128]uint16 // kVK codes are 7-bit
	hidToMacTab     [256]uint16
	winToHIDTab     [2][256]uint16 // [ext][scan]; 0 = unmapped (HID 0 is reserved)
	hidToWinTab     [256]winCode
	hidToWinVKTab   [256]uint16 // 0 = none (VK 0 is not a key)
	winVKCaptureTab [256]uint16 // vk -> hid; 0 = none
)

func init() {
	for i := range macToHIDTab {
		macToHIDTab[i] = none
	}
	for i := range hidToMacTab {
		hidToMacTab[i] = none
	}

	// Primary entries first; on a (bug) duplicate the first entry wins, and
	// the tests reject duplicates outright.
	for _, p := range macTable {
		if int(p.mac) < len(macToHIDTab) && macToHIDTab[p.mac] == none {
			macToHIDTab[p.mac] = p.hid
		}
		if int(p.hid) < len(hidToMacTab) && hidToMacTab[p.hid] == none {
			hidToMacTab[p.hid] = p.mac
		}
	}
	for _, a := range macHIDAliases {
		if int(a.hid) < len(hidToMacTab) && hidToMacTab[a.hid] == none {
			hidToMacTab[a.hid] = a.mac
		}
	}

	for _, p := range winTable {
		e := b2i(p.ext)
		if winToHIDTab[e][p.scan] == 0 {
			winToHIDTab[e][p.scan] = p.hid
		}
		if int(p.hid) < len(hidToWinTab) && !hidToWinTab[p.hid].ok {
			hidToWinTab[p.hid] = winCode{scan: p.scan, ext: p.ext, ok: true}
		}
	}
	for _, a := range winScanAliases {
		e := b2i(a.ext)
		if winToHIDTab[e][a.scan] == 0 {
			winToHIDTab[e][a.scan] = a.hid
		}
	}
	for _, a := range winHIDAliases {
		if int(a.hid) < len(hidToWinTab) && !hidToWinTab[a.hid].ok {
			hidToWinTab[a.hid] = winCode{scan: a.scan, ext: a.ext, ok: true}
		}
	}

	for _, v := range winVKTable {
		if int(v.hid) < len(hidToWinVKTab) && hidToWinVKTab[v.hid] == 0 {
			hidToWinVKTab[v.hid] = v.vk
		}
	}
	for _, v := range winVKCapture {
		if int(v.vk) < len(winVKCaptureTab) && winVKCaptureTab[v.vk] == 0 {
			winVKCaptureTab[v.vk] = v.hid
		}
	}
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// MacToHID converts a macOS virtual keycode (kVK_*) to a HID usage.
// It returns ok=false for unknown codes and for kVK_Function (fn), which is
// deliberately not forwarded.
func MacToHID(keycode uint16) (hid uint16, ok bool) {
	if int(keycode) >= len(macToHIDTab) {
		return 0, false
	}
	h := macToHIDTab[keycode]
	if h == none {
		return 0, false
	}
	return h, true
}

// HIDToMac converts a HID usage to the macOS virtual keycode to inject.
// Besides the exact inverse of MacToHID it accepts a few PC-only usages
// (PrintScreen/ScrollLock/Pause -> F13/F14/F15, ISO "#~" -> Backslash,
// Help -> Help, Muhenkan -> Eisu, Henkan and Katakana/Hiragana -> Kana).
// Usages with no Mac equivalent (e.g. F21-F24) return ok=false.
func HIDToMac(hid uint16) (keycode uint16, ok bool) {
	if int(hid) >= len(hidToMacTab) {
		return 0, false
	}
	k := hidToMacTab[hid]
	if k == none {
		return 0, false
	}
	return k, true
}

// WinToHID converts a Set-1 scancode plus the extended (E0) flag, as delivered
// by a WH_KEYBOARD_LL hook (KBDLLHOOKSTRUCT.scanCode and LLKHF_EXTENDED), to a
// HID usage.
//
// For convenience it also accepts the "_EX" form returned by
// MapVirtualKeyEx(MAPVK_VK_TO_VSC_EX): 0xE0xx is treated as extended xx, and
// 0xE11D (the E1 prefix of Pause) as Pause.
//
// (0x45, false) is Pause and (0x45, true) is NumLock, which is how the hook
// reports them; WinKeyToHID additionally disambiguates by vkCode and is the
// preferred entry point for hook callbacks. The fake-shift codes E0 2A / E0
// 36 return ok=false.
func WinToHID(scan uint16, extended bool) (hid uint16, ok bool) {
	switch scan >> 8 {
	case 0:
	case 0xE0:
		extended = true
		scan &= 0xFF
	case 0xE1:
		if scan == 0xE11D {
			return KeyPause, true
		}
		return 0, false
	default:
		return 0, false
	}
	h := winToHIDTab[b2i(extended)][scan]
	return h, h != 0
}

// WinKeyToHID is WinToHID with the hook's vkCode as a tie-breaker. Pause,
// Ctrl+Break, NumLock and PrintScreen are identified by their virtual-key
// codes (VK_PAUSE, VK_CANCEL, VK_NUMLOCK, VK_SNAPSHOT) because their
// scancode/extended-flag combinations are inconsistent across keyboards and
// drivers; every other key is identified by scancode so that the physical
// position is preserved regardless of NumLock state or layout.
func WinKeyToHID(scan uint16, extended bool, vk uint16) (hid uint16, ok bool) {
	if int(vk) < len(winVKCaptureTab) {
		if h := winVKCaptureTab[vk]; h != 0 {
			return h, true
		}
	}
	// The real Right Shift can reach a low-level hook as scanCode 0x36 WITH
	// LLKHF_EXTENDED, the same pair as the "fake shift" E0 36. Dropping it as
	// fake would lose Right Shift entirely, so trust the hook's vkCode here:
	// VK_RSHIFT with scancode 0x36 is Right Shift either way. (Fake shifts come
	// from PS/2 keyboards wrapping nav keys; USB/Bluetooth keyboards don't
	// send them, and forwarding one as a balanced Right Shift edge is harmless.)
	if vk == vkRShift && scan&0xFF == 0x36 {
		return RightShift, true
	}
	return WinToHID(scan, extended)
}

// vkRShift is Windows' VK_RSHIFT.
const vkRShift = 0xA1

// HIDToWin converts a HID usage to the Set-1 scancode and E0 flag to inject
// with SendInput (KEYEVENTF_SCANCODE, plus KEYEVENTF_EXTENDEDKEY when
// extended is true). The scancode is always <= 0xFF. Usages with no Windows
// equivalent (e.g. HID Help) return ok=false.
//
// Callers should check HIDToWinVK first; for keys it reports, inject by VK
// and still pass the scan and extended values returned here in wScan and
// KEYEVENTF_EXTENDEDKEY, which is what a real keyboard would produce.
func HIDToWin(hid uint16) (scan uint16, extended bool, ok bool) {
	if int(hid) >= len(hidToWinTab) {
		return 0, false, false
	}
	c := hidToWinTab[hid]
	if !c.ok {
		return 0, false, false
	}
	return uint16(c.scan), c.ext, true
}

// HIDToWinVK returns the Windows virtual-key code to inject for keys that are
// unreliable when injected by scancode alone. Policy: a key is listed here
// only when KEYEVENTF_SCANCODE injection is known to misbehave for it, which
// currently means Pause (VK_PAUSE), NumLock (VK_NUMLOCK), PrintScreen
// (VK_SNAPSHOT), Mute/VolumeDown/VolumeUp (VK_VOLUME_*), LANG1 (VK_IME_ON)
// and LANG2 (VK_IME_OFF). Every other key returns ok=false and should be
// injected by scancode via HIDToWin so the receiving layout is respected.
func HIDToWinVK(hid uint16) (vk uint16, ok bool) {
	if int(hid) >= len(hidToWinVKTab) {
		return 0, false
	}
	v := hidToWinVKTab[hid]
	return v, v != 0
}
