package keymap

// USB HID usage IDs on the Keyboard/Keypad page (0x07), as defined by the
// "HID Usage Tables" specification. These are the wire codes Crossdesk uses
// for every key; each OS translates to and from its native codes here.
//
// Only usages that at least one OS table maps are listed.
const (
	KeyA uint16 = 0x04
	KeyB uint16 = 0x05
	KeyC uint16 = 0x06
	KeyD uint16 = 0x07
	KeyE uint16 = 0x08
	KeyF uint16 = 0x09
	KeyG uint16 = 0x0A
	KeyH uint16 = 0x0B
	KeyI uint16 = 0x0C
	KeyJ uint16 = 0x0D
	KeyK uint16 = 0x0E
	KeyL uint16 = 0x0F
	KeyM uint16 = 0x10
	KeyN uint16 = 0x11
	KeyO uint16 = 0x12
	KeyP uint16 = 0x13
	KeyQ uint16 = 0x14
	KeyR uint16 = 0x15
	KeyS uint16 = 0x16
	KeyT uint16 = 0x17
	KeyU uint16 = 0x18
	KeyV uint16 = 0x19
	KeyW uint16 = 0x1A
	KeyX uint16 = 0x1B
	KeyY uint16 = 0x1C
	KeyZ uint16 = 0x1D

	Key1 uint16 = 0x1E
	Key2 uint16 = 0x1F
	Key3 uint16 = 0x20
	Key4 uint16 = 0x21
	Key5 uint16 = 0x22
	Key6 uint16 = 0x23
	Key7 uint16 = 0x24
	Key8 uint16 = 0x25
	Key9 uint16 = 0x26
	Key0 uint16 = 0x27

	KeyEnter        uint16 = 0x28 // Return (main block)
	KeyEscape       uint16 = 0x29
	KeyBackspace    uint16 = 0x2A // macOS "Delete"
	KeyTab          uint16 = 0x2B
	KeySpace        uint16 = 0x2C
	KeyMinus        uint16 = 0x2D
	KeyEqual        uint16 = 0x2E
	KeyLeftBracket  uint16 = 0x2F
	KeyRightBracket uint16 = 0x30
	KeyBackslash    uint16 = 0x31
	KeyNonUSHash    uint16 = 0x32 // ISO key left of Return ("#~"); shares Set-1 0x2B with Backslash
	KeySemicolon    uint16 = 0x33
	KeyQuote        uint16 = 0x34
	KeyGrave        uint16 = 0x35
	KeyComma        uint16 = 0x36
	KeyPeriod       uint16 = 0x37
	KeySlash        uint16 = 0x38
	KeyCapsLock     uint16 = 0x39

	KeyF1  uint16 = 0x3A
	KeyF2  uint16 = 0x3B
	KeyF3  uint16 = 0x3C
	KeyF4  uint16 = 0x3D
	KeyF5  uint16 = 0x3E
	KeyF6  uint16 = 0x3F
	KeyF7  uint16 = 0x40
	KeyF8  uint16 = 0x41
	KeyF9  uint16 = 0x42
	KeyF10 uint16 = 0x43
	KeyF11 uint16 = 0x44
	KeyF12 uint16 = 0x45

	KeyPrintScreen uint16 = 0x46
	KeyScrollLock  uint16 = 0x47
	KeyPause       uint16 = 0x48
	KeyInsert      uint16 = 0x49
	KeyHome        uint16 = 0x4A
	KeyPageUp      uint16 = 0x4B
	KeyDelete      uint16 = 0x4C // forward delete
	KeyEnd         uint16 = 0x4D
	KeyPageDown    uint16 = 0x4E
	KeyRight       uint16 = 0x4F
	KeyLeft        uint16 = 0x50
	KeyDown        uint16 = 0x51
	KeyUp          uint16 = 0x52

	KeyNumLock     uint16 = 0x53 // "Keypad Num Lock and Clear"; macOS keypad Clear
	KeypadSlash    uint16 = 0x54
	KeypadAsterisk uint16 = 0x55
	KeypadMinus    uint16 = 0x56
	KeypadPlus     uint16 = 0x57
	KeypadEnter    uint16 = 0x58
	Keypad1        uint16 = 0x59
	Keypad2        uint16 = 0x5A
	Keypad3        uint16 = 0x5B
	Keypad4        uint16 = 0x5C
	Keypad5        uint16 = 0x5D
	Keypad6        uint16 = 0x5E
	Keypad7        uint16 = 0x5F
	Keypad8        uint16 = 0x60
	Keypad9        uint16 = 0x61
	Keypad0        uint16 = 0x62
	KeypadPeriod   uint16 = 0x63

	KeyIntlBackslash uint16 = 0x64 // ISO key between left Shift and Z (macOS kVK_ISO_Section)
	KeyApplication   uint16 = 0x65 // Windows "Menu"/Apps key
	KeypadEqual      uint16 = 0x67

	KeyF13 uint16 = 0x68
	KeyF14 uint16 = 0x69
	KeyF15 uint16 = 0x6A
	KeyF16 uint16 = 0x6B
	KeyF17 uint16 = 0x6C
	KeyF18 uint16 = 0x6D
	KeyF19 uint16 = 0x6E
	KeyF20 uint16 = 0x6F
	KeyF21 uint16 = 0x70
	KeyF22 uint16 = 0x71
	KeyF23 uint16 = 0x72
	KeyF24 uint16 = 0x73

	KeyHelp       uint16 = 0x75
	KeyMute       uint16 = 0x7F
	KeyVolumeUp   uint16 = 0x80
	KeyVolumeDown uint16 = 0x81
	KeypadComma   uint16 = 0x85 // JIS keypad comma / Brazilian keypad "."

	KeyIntlRo           uint16 = 0x87 // JIS "ろ" / "_" key (International1)
	KeyKatakanaHiragana uint16 = 0x88 // International2
	KeyIntlYen          uint16 = 0x89 // JIS "¥" key (International3)
	KeyHenkan           uint16 = 0x8A // International4 (convert)
	KeyMuhenkan         uint16 = 0x8B // International5 (no-convert)
	KeyLang1            uint16 = 0x90 // Kana (macOS) / Hangul toggle
	KeyLang2            uint16 = 0x91 // Eisu (macOS) / Hanja

	LeftCtrl   uint16 = 0xE0
	LeftShift  uint16 = 0xE1
	LeftAlt    uint16 = 0xE2 // macOS Option
	LeftGUI    uint16 = 0xE3 // macOS Command, Windows key
	RightCtrl  uint16 = 0xE4
	RightShift uint16 = 0xE5
	RightAlt   uint16 = 0xE6 // macOS right Option, Windows AltGr
	RightGUI   uint16 = 0xE7
)

// IsModifier reports whether hid is one of the eight modifier usages
// LeftCtrl (0xE0) through RightGUI (0xE7).
func IsModifier(hid uint16) bool {
	return hid >= LeftCtrl && hid <= RightGUI
}
