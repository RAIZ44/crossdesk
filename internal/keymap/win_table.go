package keymap

// winPair is one Windows entry: a PS/2 Scan Code Set 1 make code as reported
// in KBDLLHOOKSTRUCT.scanCode, plus whether the key carries the E0 prefix
// (reported by the hook as LLKHF_EXTENDED, injected with KEYEVENTF_EXTENDEDKEY).
type winPair struct {
	scan uint8
	ext  bool
	hid  uint16
}

// winTable is the primary, bijective Windows mapping: every (scan, ext) pair
// and every HID usage appears at most once, so WinToHID and HIDToWin are exact
// inverses over it.
//
// Pause / NumLock: the physical Pause key sends the E1 1D 45 sequence, which a
// low-level hook cannot express; the hook reports it as scanCode 0x45 WITHOUT
// LLKHF_EXTENDED (vkCode VK_PAUSE). NumLock sends plain 0x45 on the wire, but
// Windows treats it as an extended key and the hook reports scanCode 0x45 WITH
// LLKHF_EXTENDED (vkCode VK_NUMLOCK). We therefore map (0x45, ext) -> NumLock
// and (0x45, !ext) -> Pause. Because some keyboard drivers and remote-input
// tools get the flag wrong, the Windows platform should prefer WinKeyToHID,
// which resolves the two by vkCode first.
//
// The E0 2A / E0 36 "fake shift" codes that the keyboard wraps around the nav
// cluster and PrintScreen are intentionally not mapped (WinToHID returns
// ok=false) so they are dropped instead of being forwarded as Shift.
var winTable = [...]winPair{
	{0x01, false, KeyEscape},
	{0x02, false, Key1}, {0x03, false, Key2}, {0x04, false, Key3},
	{0x05, false, Key4}, {0x06, false, Key5}, {0x07, false, Key6},
	{0x08, false, Key7}, {0x09, false, Key8}, {0x0A, false, Key9},
	{0x0B, false, Key0},
	{0x0C, false, KeyMinus},
	{0x0D, false, KeyEqual},
	{0x0E, false, KeyBackspace},
	{0x0F, false, KeyTab},
	{0x10, false, KeyQ}, {0x11, false, KeyW}, {0x12, false, KeyE},
	{0x13, false, KeyR}, {0x14, false, KeyT}, {0x15, false, KeyY},
	{0x16, false, KeyU}, {0x17, false, KeyI}, {0x18, false, KeyO},
	{0x19, false, KeyP},
	{0x1A, false, KeyLeftBracket},
	{0x1B, false, KeyRightBracket},
	{0x1C, false, KeyEnter},
	{0x1D, false, LeftCtrl},
	{0x1E, false, KeyA}, {0x1F, false, KeyS}, {0x20, false, KeyD},
	{0x21, false, KeyF}, {0x22, false, KeyG}, {0x23, false, KeyH},
	{0x24, false, KeyJ}, {0x25, false, KeyK}, {0x26, false, KeyL},
	{0x27, false, KeySemicolon},
	{0x28, false, KeyQuote},
	{0x29, false, KeyGrave},
	{0x2A, false, LeftShift},
	{0x2B, false, KeyBackslash}, // also the ISO "#~" key, see winHIDAliases
	{0x2C, false, KeyZ}, {0x2D, false, KeyX}, {0x2E, false, KeyC},
	{0x2F, false, KeyV}, {0x30, false, KeyB}, {0x31, false, KeyN},
	{0x32, false, KeyM},
	{0x33, false, KeyComma},
	{0x34, false, KeyPeriod},
	{0x35, false, KeySlash},
	{0x36, false, RightShift},
	{0x37, false, KeypadAsterisk},
	{0x38, false, LeftAlt},
	{0x39, false, KeySpace},
	{0x3A, false, KeyCapsLock},
	{0x3B, false, KeyF1}, {0x3C, false, KeyF2}, {0x3D, false, KeyF3},
	{0x3E, false, KeyF4}, {0x3F, false, KeyF5}, {0x40, false, KeyF6},
	{0x41, false, KeyF7}, {0x42, false, KeyF8}, {0x43, false, KeyF9},
	{0x44, false, KeyF10},
	{0x45, false, KeyPause}, // see Pause / NumLock note above
	{0x46, false, KeyScrollLock},
	{0x47, false, Keypad7}, {0x48, false, Keypad8}, {0x49, false, Keypad9},
	{0x4A, false, KeypadMinus},
	{0x4B, false, Keypad4}, {0x4C, false, Keypad5}, {0x4D, false, Keypad6},
	{0x4E, false, KeypadPlus},
	{0x4F, false, Keypad1}, {0x50, false, Keypad2}, {0x51, false, Keypad3},
	{0x52, false, Keypad0},
	{0x53, false, KeypadPeriod},
	{0x56, false, KeyIntlBackslash},
	{0x57, false, KeyF11},
	{0x58, false, KeyF12},
	{0x59, false, KeypadEqual},
	{0x64, false, KeyF13}, {0x65, false, KeyF14}, {0x66, false, KeyF15},
	{0x67, false, KeyF16}, {0x68, false, KeyF17}, {0x69, false, KeyF18},
	{0x6A, false, KeyF19}, {0x6B, false, KeyF20}, {0x6C, false, KeyF21},
	{0x6D, false, KeyF22}, {0x6E, false, KeyF23}, {0x76, false, KeyF24},
	{0x70, false, KeyKatakanaHiragana},
	{0x73, false, KeyIntlRo},
	{0x79, false, KeyHenkan},
	{0x7B, false, KeyMuhenkan},
	{0x7D, false, KeyIntlYen},
	{0x7E, false, KeypadComma},
	// Korean/Japanese language keys. These keys send a single make code with
	// no break code and have no entry in most layouts' scancode tables, so
	// injection goes through HIDToWinVK; the scancodes are kept for capture
	// and so HIDToWin has a value to put in wScan.
	{0xF1, false, KeyLang2},
	{0xF2, false, KeyLang1},

	{0x1C, true, KeypadEnter},
	{0x1D, true, RightCtrl},
	{0x20, true, KeyMute},
	{0x2E, true, KeyVolumeDown},
	{0x30, true, KeyVolumeUp},
	{0x35, true, KeypadSlash},
	{0x37, true, KeyPrintScreen},
	{0x38, true, RightAlt},
	{0x45, true, KeyNumLock}, // see Pause / NumLock note above
	{0x47, true, KeyHome},
	{0x48, true, KeyUp},
	{0x49, true, KeyPageUp},
	{0x4B, true, KeyLeft},
	{0x4D, true, KeyRight},
	{0x4F, true, KeyEnd},
	{0x50, true, KeyDown},
	{0x51, true, KeyPageDown},
	{0x52, true, KeyInsert},
	{0x53, true, KeyDelete},
	{0x5B, true, LeftGUI},
	{0x5C, true, RightGUI},
	{0x5D, true, KeyApplication},
}

// winScanAliases are one-way (scan, ext) -> HID mappings for alternate codes
// the hook can report for a key already in winTable. WinToHID consults them
// only for codes absent from winTable; HIDToWin never produces them.
var winScanAliases = [...]winPair{
	// Alt+PrintScreen is reported as the legacy SysRq code 0x54.
	{0x54, false, KeyPrintScreen},
	// Ctrl+Pause is reported as Break: E0 46 (vkCode VK_CANCEL). Forward it
	// as Pause; the receiver still sees Ctrl held, so it becomes Ctrl+Break.
	{0x46, true, KeyPause},
	// Some drivers flag the Hanja/Hangul codes as extended.
	{0xF1, true, KeyLang2},
	{0xF2, true, KeyLang1},
}

// winHIDAliases are one-way HID -> (scan, ext) mappings for usages that have
// no Set-1 code of their own. HIDToWin consults them only for usages absent
// from winTable; WinToHID never produces these HID usages.
var winHIDAliases = [...]winPair{
	// Set 1 has a single code for the ANSI "\|" key and the ISO "#~" key.
	{0x2B, false, KeyNonUSHash},
}

// Windows virtual-key codes used by the VK paths (WinUser.h).
const (
	vkCancel     = 0x03 // Ctrl+Break
	vkPause      = 0x13
	vkIMEOn      = 0x16
	vkIMEOff     = 0x1A
	vkSnapshot   = 0x2C // PrintScreen
	vkNumLock    = 0x90
	vkVolumeMute = 0xAD
	vkVolumeDown = 0xAE
	vkVolumeUp   = 0xAF
)

// winVKPair pairs a HID usage with a Windows virtual-key code.
type winVKPair struct {
	hid uint16
	vk  uint16
}

// winVKTable lists the keys HIDToWinVK reports: keys whose scancode cannot
// be injected faithfully with KEYEVENTF_SCANCODE.
//
//   - Pause: its real make sequence is E1 1D 45; SendInput cannot send the E1
//     prefix, and a bare 0x45 is translated as NumLock by most layouts.
//   - NumLock: injecting scancode 0x45 is ambiguous with Pause (above), and
//     the VK path is the one that reliably updates the toggle state/LED.
//   - PrintScreen: several consumers (the Snipping Tool / Win+PrtSc shortcut,
//     games, remote desktops) only react to VK_SNAPSHOT; scancode E0 37 is
//     frequently ignored.
//   - Mute / Volume: on most systems these come from the HID Consumer page,
//     not from Set-1 scancodes, and layouts may lack a scancode translation;
//     the shell handles the VK_VOLUME_* codes directly.
//   - LANG1 / LANG2: no layout scancode translation (see winTable). Their
//     only Mac producers are the JIS Kana / Eisu keys, whose meaning is
//     "switch IME to Japanese input" / "switch to direct input", which is
//     exactly VK_IME_ON / VK_IME_OFF (Windows 10 1903+ Microsoft IME; older
//     IMEs ignore them harmlessly).
var winVKTable = [...]winVKPair{
	{KeyPause, vkPause},
	{KeyNumLock, vkNumLock},
	{KeyPrintScreen, vkSnapshot},
	{KeyMute, vkVolumeMute},
	{KeyVolumeDown, vkVolumeDown},
	{KeyVolumeUp, vkVolumeUp},
	{KeyLang1, vkIMEOn},
	{KeyLang2, vkIMEOff},
}

// winVKCapture resolves keys whose hook scanCode/flags are ambiguous by
// their vkCode (used by WinKeyToHID).
var winVKCapture = [...]winVKPair{
	{KeyPause, vkPause},
	{KeyPause, vkCancel},
	{KeyNumLock, vkNumLock},
	{KeyPrintScreen, vkSnapshot},
}
