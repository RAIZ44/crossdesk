package keymap

// macOS virtual key codes (kVK_* from HIToolbox/Events.h). They identify a
// physical key position and are independent of the active keyboard layout,
// which is exactly what we want: the receiving OS applies its own layout.
const (
	kVKAnsiA            = 0x00
	kVKAnsiS            = 0x01
	kVKAnsiD            = 0x02
	kVKAnsiF            = 0x03
	kVKAnsiH            = 0x04
	kVKAnsiG            = 0x05
	kVKAnsiZ            = 0x06
	kVKAnsiX            = 0x07
	kVKAnsiC            = 0x08
	kVKAnsiV            = 0x09
	kVKISOSection       = 0x0A
	kVKAnsiB            = 0x0B
	kVKAnsiQ            = 0x0C
	kVKAnsiW            = 0x0D
	kVKAnsiE            = 0x0E
	kVKAnsiR            = 0x0F
	kVKAnsiY            = 0x10
	kVKAnsiT            = 0x11
	kVKAnsi1            = 0x12
	kVKAnsi2            = 0x13
	kVKAnsi3            = 0x14
	kVKAnsi4            = 0x15
	kVKAnsi6            = 0x16
	kVKAnsi5            = 0x17
	kVKAnsiEqual        = 0x18
	kVKAnsi9            = 0x19
	kVKAnsi7            = 0x1A
	kVKAnsiMinus        = 0x1B
	kVKAnsi8            = 0x1C
	kVKAnsi0            = 0x1D
	kVKAnsiRightBracket = 0x1E
	kVKAnsiO            = 0x1F
	kVKAnsiU            = 0x20
	kVKAnsiLeftBracket  = 0x21
	kVKAnsiI            = 0x22
	kVKAnsiP            = 0x23
	kVKReturn           = 0x24
	kVKAnsiL            = 0x25
	kVKAnsiJ            = 0x26
	kVKAnsiQuote        = 0x27
	kVKAnsiK            = 0x28
	kVKAnsiSemicolon    = 0x29
	kVKAnsiBackslash    = 0x2A
	kVKAnsiComma        = 0x2B
	kVKAnsiSlash        = 0x2C
	kVKAnsiN            = 0x2D
	kVKAnsiM            = 0x2E
	kVKAnsiPeriod       = 0x2F
	kVKTab              = 0x30
	kVKSpace            = 0x31
	kVKAnsiGrave        = 0x32
	kVKDelete           = 0x33 // Backspace
	kVKEscape           = 0x35
	kVKRightCommand     = 0x36
	kVKCommand          = 0x37
	kVKShift            = 0x38
	kVKCapsLock         = 0x39
	kVKOption           = 0x3A
	kVKControl          = 0x3B
	kVKRightShift       = 0x3C
	kVKRightOption      = 0x3D
	kVKRightControl     = 0x3E
	kVKFunction         = 0x3F // deliberately NOT mapped (see macTable)
	kVKF17              = 0x40
	kVKAnsiKeypadPeriod = 0x41
	kVKAnsiKeypadMult   = 0x43
	kVKAnsiKeypadPlus   = 0x45
	kVKAnsiKeypadClear  = 0x47
	kVKVolumeUp         = 0x48
	kVKVolumeDown       = 0x49
	kVKMute             = 0x4A
	kVKAnsiKeypadDivide = 0x4B
	kVKAnsiKeypadEnter  = 0x4C
	kVKAnsiKeypadMinus  = 0x4E
	kVKF18              = 0x4F
	kVKF19              = 0x50
	kVKAnsiKeypadEquals = 0x51
	kVKAnsiKeypad0      = 0x52
	kVKAnsiKeypad1      = 0x53
	kVKAnsiKeypad2      = 0x54
	kVKAnsiKeypad3      = 0x55
	kVKAnsiKeypad4      = 0x56
	kVKAnsiKeypad5      = 0x57
	kVKAnsiKeypad6      = 0x58
	kVKAnsiKeypad7      = 0x59
	kVKF20              = 0x5A
	kVKAnsiKeypad8      = 0x5B
	kVKAnsiKeypad9      = 0x5C
	kVKJISYen           = 0x5D
	kVKJISUnderscore    = 0x5E
	kVKJISKeypadComma   = 0x5F
	kVKF5               = 0x60
	kVKF6               = 0x61
	kVKF7               = 0x62
	kVKF3               = 0x63
	kVKF8               = 0x64
	kVKF9               = 0x65
	kVKJISEisu          = 0x66
	kVKF11              = 0x67
	kVKJISKana          = 0x68
	kVKF13              = 0x69
	kVKF16              = 0x6A
	kVKF14              = 0x6B
	kVKF10              = 0x6D
	kVKContextualMenu   = 0x6E
	kVKF12              = 0x6F
	kVKF15              = 0x71
	kVKHelp             = 0x72
	kVKHome             = 0x73
	kVKPageUp           = 0x74
	kVKForwardDelete    = 0x75
	kVKF4               = 0x76
	kVKEnd              = 0x77
	kVKF2               = 0x78
	kVKPageDown         = 0x79
	kVKF1               = 0x7A
	kVKLeftArrow        = 0x7B
	kVKRightArrow       = 0x7C
	kVKDownArrow        = 0x7D
	kVKUpArrow          = 0x7E
)

// macPair is one bijective kVK <-> HID entry.
type macPair struct {
	mac uint16
	hid uint16
}

// macTable is the primary, bijective macOS mapping: every kVK code and every
// HID usage appears at most once, so MacToHID and HIDToMac are exact inverses
// over it.
//
// Notes on non-obvious entries:
//   - kVK_Function (fn) is not mapped. macOS consumes it itself (it changes
//     what the F-row and arrows produce) and there is no equivalent key on a
//     PC; forwarding it would only produce a dead key on the peer.
//   - kVK_ISO_Section is mapped to IntlBackslash (0x64) by its kVK name. On
//     some ISO Apple keyboards macOS reports the Section and Grave keycodes
//     swapped relative to their physical position (it depends on the
//     keyboard type macOS detected); we follow the kVK meaning, as apps on
//     the Mac do.
//   - kVK_Help is the key in the Insert position on Apple extended keyboards
//     and is what macOS reports for a PC keyboard's Insert, so it maps to
//     Insert (0x49), not to HID Help.
//   - kVK_ANSI_KeypadClear sits where NumLock is on a PC keypad; the HID
//     usage 0x53 is literally "Keypad Num Lock and Clear".
//   - kVK_F13..F15 are mapped to HID F13..F15. A PC keyboard's PrintScreen,
//     ScrollLock and Pause arrive on macOS as F13/F14/F15, but we cannot tell
//     them apart from real F13..F15, so the Mac meaning wins. The reverse
//     direction maps PrintScreen/ScrollLock/Pause to F13/F14/F15 as aliases
//     (macHIDAliases).
//   - kVK_JIS_Eisu/kVK_JIS_Kana map to LANG2/LANG1, which is how Apple's
//     own JIS keyboards report them over USB.
var macTable = [...]macPair{
	{kVKAnsiA, KeyA}, {kVKAnsiB, KeyB}, {kVKAnsiC, KeyC}, {kVKAnsiD, KeyD},
	{kVKAnsiE, KeyE}, {kVKAnsiF, KeyF}, {kVKAnsiG, KeyG}, {kVKAnsiH, KeyH},
	{kVKAnsiI, KeyI}, {kVKAnsiJ, KeyJ}, {kVKAnsiK, KeyK}, {kVKAnsiL, KeyL},
	{kVKAnsiM, KeyM}, {kVKAnsiN, KeyN}, {kVKAnsiO, KeyO}, {kVKAnsiP, KeyP},
	{kVKAnsiQ, KeyQ}, {kVKAnsiR, KeyR}, {kVKAnsiS, KeyS}, {kVKAnsiT, KeyT},
	{kVKAnsiU, KeyU}, {kVKAnsiV, KeyV}, {kVKAnsiW, KeyW}, {kVKAnsiX, KeyX},
	{kVKAnsiY, KeyY}, {kVKAnsiZ, KeyZ},

	{kVKAnsi1, Key1}, {kVKAnsi2, Key2}, {kVKAnsi3, Key3}, {kVKAnsi4, Key4},
	{kVKAnsi5, Key5}, {kVKAnsi6, Key6}, {kVKAnsi7, Key7}, {kVKAnsi8, Key8},
	{kVKAnsi9, Key9}, {kVKAnsi0, Key0},

	{kVKReturn, KeyEnter},
	{kVKEscape, KeyEscape},
	{kVKDelete, KeyBackspace},
	{kVKTab, KeyTab},
	{kVKSpace, KeySpace},
	{kVKAnsiMinus, KeyMinus},
	{kVKAnsiEqual, KeyEqual},
	{kVKAnsiLeftBracket, KeyLeftBracket},
	{kVKAnsiRightBracket, KeyRightBracket},
	{kVKAnsiBackslash, KeyBackslash},
	{kVKAnsiSemicolon, KeySemicolon},
	{kVKAnsiQuote, KeyQuote},
	{kVKAnsiGrave, KeyGrave},
	{kVKAnsiComma, KeyComma},
	{kVKAnsiPeriod, KeyPeriod},
	{kVKAnsiSlash, KeySlash},
	{kVKCapsLock, KeyCapsLock},
	{kVKISOSection, KeyIntlBackslash},
	{kVKJISYen, KeyIntlYen},
	{kVKJISUnderscore, KeyIntlRo},
	{kVKJISEisu, KeyLang2},
	{kVKJISKana, KeyLang1},

	{kVKF1, KeyF1}, {kVKF2, KeyF2}, {kVKF3, KeyF3}, {kVKF4, KeyF4},
	{kVKF5, KeyF5}, {kVKF6, KeyF6}, {kVKF7, KeyF7}, {kVKF8, KeyF8},
	{kVKF9, KeyF9}, {kVKF10, KeyF10}, {kVKF11, KeyF11}, {kVKF12, KeyF12},
	{kVKF13, KeyF13}, {kVKF14, KeyF14}, {kVKF15, KeyF15}, {kVKF16, KeyF16},
	{kVKF17, KeyF17}, {kVKF18, KeyF18}, {kVKF19, KeyF19}, {kVKF20, KeyF20},

	{kVKHelp, KeyInsert},
	{kVKHome, KeyHome},
	{kVKPageUp, KeyPageUp},
	{kVKForwardDelete, KeyDelete},
	{kVKEnd, KeyEnd},
	{kVKPageDown, KeyPageDown},
	{kVKRightArrow, KeyRight},
	{kVKLeftArrow, KeyLeft},
	{kVKDownArrow, KeyDown},
	{kVKUpArrow, KeyUp},
	{kVKContextualMenu, KeyApplication},

	{kVKAnsiKeypadClear, KeyNumLock},
	{kVKAnsiKeypadDivide, KeypadSlash},
	{kVKAnsiKeypadMult, KeypadAsterisk},
	{kVKAnsiKeypadMinus, KeypadMinus},
	{kVKAnsiKeypadPlus, KeypadPlus},
	{kVKAnsiKeypadEnter, KeypadEnter},
	{kVKAnsiKeypad1, Keypad1}, {kVKAnsiKeypad2, Keypad2},
	{kVKAnsiKeypad3, Keypad3}, {kVKAnsiKeypad4, Keypad4},
	{kVKAnsiKeypad5, Keypad5}, {kVKAnsiKeypad6, Keypad6},
	{kVKAnsiKeypad7, Keypad7}, {kVKAnsiKeypad8, Keypad8},
	{kVKAnsiKeypad9, Keypad9}, {kVKAnsiKeypad0, Keypad0},
	{kVKAnsiKeypadPeriod, KeypadPeriod},
	{kVKAnsiKeypadEquals, KeypadEqual},
	{kVKJISKeypadComma, KeypadComma},

	{kVKMute, KeyMute},
	{kVKVolumeUp, KeyVolumeUp},
	{kVKVolumeDown, KeyVolumeDown},

	{kVKControl, LeftCtrl},
	{kVKShift, LeftShift},
	{kVKOption, LeftAlt},
	{kVKCommand, LeftGUI},
	{kVKRightControl, RightCtrl},
	{kVKRightShift, RightShift},
	{kVKRightOption, RightAlt},
	{kVKRightCommand, RightGUI},
}

// macHIDAliases are one-way HID -> kVK mappings for usages that have no
// exact Mac key but a well-established Mac counterpart. They are consulted by
// HIDToMac only when the HID usage is absent from macTable, so they never
// shadow a primary entry, and MacToHID never produces these HID usages.
var macHIDAliases = [...]macPair{
	// What macOS itself does with a PC keyboard's PrintScreen / ScrollLock /
	// Pause: they become F13 / F14 / F15.
	{kVKF13, KeyPrintScreen},
	{kVKF14, KeyScrollLock},
	{kVKF15, KeyPause},
	// The ISO "#~" key: macOS reports it as kVK_ANSI_Backslash.
	{kVKAnsiBackslash, KeyNonUSHash},
	// HID Help has no separate Mac key; kVK_Help is the closest by name.
	{kVKHelp, KeyHelp},
	// Windows JIS conversion keys by physical position around the space bar:
	// Muhenkan (left of space) ~ Eisu, Henkan and Katakana/Hiragana (right of
	// space) ~ Kana.
	{kVKJISEisu, KeyMuhenkan},
	{kVKJISKana, KeyHenkan},
	{kVKJISKana, KeyKatakanaHiragana},
}
