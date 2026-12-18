package keymap

import "testing"

func TestMacRoundTrip(t *testing.T) {
	for _, p := range macTable {
		h, ok := MacToHID(p.mac)
		if !ok || h != p.hid {
			t.Errorf("MacToHID(%#02x) = %#02x,%v; want %#02x", p.mac, h, ok, p.hid)
		}
		m, ok := HIDToMac(p.hid)
		if !ok || m != p.mac {
			t.Errorf("HIDToMac(%#02x) = %#02x,%v; want %#02x", p.hid, m, ok, p.mac)
		}
	}
}

func TestWinRoundTrip(t *testing.T) {
	for _, p := range winTable {
		h, ok := WinToHID(uint16(p.scan), p.ext)
		if !ok || h != p.hid {
			t.Errorf("WinToHID(%#02x,%v) = %#02x,%v; want %#02x", p.scan, p.ext, h, ok, p.hid)
		}
		s, e, ok := HIDToWin(p.hid)
		if !ok || s != uint16(p.scan) || e != p.ext {
			t.Errorf("HIDToWin(%#02x) = %#02x,%v,%v; want %#02x,%v", p.hid, s, e, ok, p.scan, p.ext)
		}
	}
}

// Every native code reachable through MacToHID / WinToHID must round-trip,
// i.e. the forward tables contain nothing that is not in the primary list
// except the documented aliases.
func TestForwardTablesHaveNoStrayEntries(t *testing.T) {
	for k := 0; k < 0x10000; k++ {
		h, ok := MacToHID(uint16(k))
		if !ok {
			continue
		}
		if m, ok2 := HIDToMac(h); !ok2 || int(m) != k {
			t.Errorf("mac %#02x -> hid %#02x -> mac %#02x,%v", k, h, m, ok2)
		}
	}
	for ext := 0; ext < 2; ext++ {
		for s := 0; s < 0x100; s++ {
			h, ok := WinToHID(uint16(s), ext == 1)
			if !ok {
				continue
			}
			if isWinScanAlias(uint8(s), ext == 1) {
				continue
			}
			s2, e2, ok2 := HIDToWin(h)
			if !ok2 || int(s2) != s || e2 != (ext == 1) {
				t.Errorf("win %#02x/%v -> hid %#02x -> %#02x/%v,%v", s, ext == 1, h, s2, e2, ok2)
			}
		}
	}
}

func isWinScanAlias(scan uint8, ext bool) bool {
	for _, a := range winScanAliases {
		if a.scan == scan && a.ext == ext {
			return true
		}
	}
	return false
}

func TestNoDuplicates(t *testing.T) {
	macSeen := map[uint16]bool{}
	hidSeen := map[uint16]bool{}
	for _, p := range macTable {
		if macSeen[p.mac] {
			t.Errorf("macTable: kVK %#02x listed twice", p.mac)
		}
		if hidSeen[p.hid] {
			t.Errorf("macTable: HID %#02x listed twice", p.hid)
		}
		macSeen[p.mac], hidSeen[p.hid] = true, true
	}
	aliasSeen := map[uint16]bool{}
	for _, a := range macHIDAliases {
		if hidSeen[a.hid] {
			t.Errorf("macHIDAliases: HID %#02x shadows a primary entry", a.hid)
		}
		if aliasSeen[a.hid] {
			t.Errorf("macHIDAliases: HID %#02x listed twice", a.hid)
		}
		aliasSeen[a.hid] = true
		if !macSeen[a.mac] {
			t.Errorf("macHIDAliases: target kVK %#02x is not a primary key", a.mac)
		}
	}

	type sc struct {
		s uint8
		e bool
	}
	winSeen := map[sc]bool{}
	hidSeen = map[uint16]bool{}
	for _, p := range winTable {
		k := sc{p.scan, p.ext}
		if winSeen[k] {
			t.Errorf("winTable: scan %#02x/%v listed twice", p.scan, p.ext)
		}
		if hidSeen[p.hid] {
			t.Errorf("winTable: HID %#02x listed twice", p.hid)
		}
		winSeen[k], hidSeen[p.hid] = true, true
	}
	for _, a := range winScanAliases {
		k := sc{a.scan, a.ext}
		if winSeen[k] {
			t.Errorf("winScanAliases: scan %#02x/%v shadows a primary entry", a.scan, a.ext)
		}
		winSeen[k] = true
		if !hidSeen[a.hid] {
			t.Errorf("winScanAliases: HID %#02x is not a primary key", a.hid)
		}
	}
	aliasSeen = map[uint16]bool{}
	for _, a := range winHIDAliases {
		if hidSeen[a.hid] || aliasSeen[a.hid] {
			t.Errorf("winHIDAliases: HID %#02x duplicated or shadows a primary entry", a.hid)
		}
		aliasSeen[a.hid] = true
		if h, ok := WinToHID(uint16(a.scan), a.ext); !ok || h == a.hid {
			t.Errorf("winHIDAliases: target %#02x/%v must be a primary key of another usage", a.scan, a.ext)
		}
	}

	vkHID := map[uint16]bool{}
	for _, v := range winVKTable {
		if vkHID[v.hid] {
			t.Errorf("winVKTable: HID %#02x listed twice", v.hid)
		}
		vkHID[v.hid] = true
		if _, _, ok := HIDToWin(v.hid); !ok {
			t.Errorf("winVKTable: HID %#02x has no scancode for wScan", v.hid)
		}
	}
	vkSeen := map[uint16]bool{}
	for _, v := range winVKCapture {
		if vkSeen[v.vk] {
			t.Errorf("winVKCapture: VK %#02x listed twice", v.vk)
		}
		vkSeen[v.vk] = true
	}
}

func TestAliases(t *testing.T) {
	macAlias := []struct{ hid, mac uint16 }{
		{KeyPrintScreen, kVKF13},
		{KeyScrollLock, kVKF14},
		{KeyPause, kVKF15},
		{KeyNonUSHash, kVKAnsiBackslash},
		{KeyHelp, kVKHelp},
		{KeyMuhenkan, kVKJISEisu},
		{KeyHenkan, kVKJISKana},
		{KeyKatakanaHiragana, kVKJISKana},
	}
	for _, c := range macAlias {
		if m, ok := HIDToMac(c.hid); !ok || m != c.mac {
			t.Errorf("HIDToMac(%#02x) = %#02x,%v; want %#02x", c.hid, m, ok, c.mac)
		}
	}
	winAlias := []struct {
		scan uint16
		ext  bool
		hid  uint16
	}{
		{0x54, false, KeyPrintScreen},
		{0x46, true, KeyPause},
		{0xF1, true, KeyLang2},
		{0xF2, true, KeyLang1},
		{0xE01D, false, RightCtrl}, // MAPVK_VK_TO_VSC_EX form
		{0xE05B, false, LeftGUI},
		{0xE11D, false, KeyPause},
	}
	for _, c := range winAlias {
		if h, ok := WinToHID(c.scan, c.ext); !ok || h != c.hid {
			t.Errorf("WinToHID(%#04x,%v) = %#02x,%v; want %#02x", c.scan, c.ext, h, ok, c.hid)
		}
	}
	if s, e, ok := HIDToWin(KeyNonUSHash); !ok || s != 0x2B || e {
		t.Errorf("HIDToWin(NonUSHash) = %#02x,%v,%v; want 0x2b,false", s, e, ok)
	}
}

func TestSpotChecks(t *testing.T) {
	mac := []struct{ mac, hid uint16 }{
		{0x00, KeyA},
		{0x37, LeftGUI},
		{0x36, RightGUI},
		{0x3C, RightShift},
		{0x3D, RightAlt},
		{0x3E, RightCtrl},
		{0x0A, KeyIntlBackslash},
		{0x5D, KeyIntlYen},
		{0x5E, KeyIntlRo},
		{0x66, KeyLang2},
		{0x68, KeyLang1},
		{0x72, KeyInsert},
		{0x75, KeyDelete},
		{0x6E, KeyApplication},
		{0x69, KeyF13},
		{0x5A, KeyF20},
		{0x4C, KeypadEnter},
		{0x24, KeyEnter},
		{0x33, KeyBackspace},
		{0x47, KeyNumLock},
	}
	for _, c := range mac {
		if h, ok := MacToHID(c.mac); !ok || h != c.hid {
			t.Errorf("MacToHID(%#02x) = %#02x,%v; want %#02x", c.mac, h, ok, c.hid)
		}
	}
	if h, ok := MacToHID(kVKFunction); ok {
		t.Errorf("MacToHID(kVK_Function) = %#02x, want unmapped", h)
	}

	win := []struct {
		scan uint16
		ext  bool
		hid  uint16
	}{
		{0x1E, false, KeyA},
		{0x01, false, KeyEscape},
		{0x1D, false, LeftCtrl},
		{0x1D, true, RightCtrl},
		{0x38, true, RightAlt},
		{0x5B, true, LeftGUI},
		{0x5C, true, RightGUI},
		{0x5D, true, KeyApplication},
		{0x1C, true, KeypadEnter},
		{0x1C, false, KeyEnter},
		{0x35, true, KeypadSlash},
		{0x35, false, KeySlash},
		{0x48, true, KeyUp},
		{0x48, false, Keypad8},
		{0x53, true, KeyDelete},
		{0x53, false, KeypadPeriod},
		{0x45, true, KeyNumLock},
		{0x45, false, KeyPause},
		{0x37, true, KeyPrintScreen},
		{0x64, false, KeyF13},
		{0x76, false, KeyF24},
		{0x56, false, KeyIntlBackslash},
		{0x73, false, KeyIntlRo},
		{0x7D, false, KeyIntlYen},
		{0x70, false, KeyKatakanaHiragana},
		{0x79, false, KeyHenkan},
		{0x7B, false, KeyMuhenkan},
	}
	for _, c := range win {
		if h, ok := WinToHID(c.scan, c.ext); !ok || h != c.hid {
			t.Errorf("WinToHID(%#02x,%v) = %#02x,%v; want %#02x", c.scan, c.ext, h, ok, c.hid)
		}
	}
	// Fake shifts are dropped.
	for _, s := range []uint16{0x2A, 0x36} {
		if h, ok := WinToHID(s, true); ok {
			t.Errorf("WinToHID(E0 %#02x) = %#02x, want unmapped", s, h)
		}
	}
}

func TestVK(t *testing.T) {
	want := map[uint16]uint16{
		KeyPause:       0x13,
		KeyPrintScreen: 0x2C,
		KeyNumLock:     0x90,
		KeyMute:        0xAD,
		KeyVolumeDown:  0xAE,
		KeyVolumeUp:    0xAF,
		KeyLang1:       0x16,
		KeyLang2:       0x1A,
	}
	for h := 0; h < 0x10000; h++ {
		vk, ok := HIDToWinVK(uint16(h))
		w, wantOK := want[uint16(h)]
		if ok != wantOK || vk != w {
			t.Errorf("HIDToWinVK(%#02x) = %#02x,%v; want %#02x,%v", h, vk, ok, w, wantOK)
		}
	}

	cases := []struct {
		scan uint16
		ext  bool
		vk   uint16
		hid  uint16
	}{
		{0x45, false, 0x13, KeyPause},
		{0x45, true, 0x13, KeyPause}, // driver set the flag wrongly
		{0x45, false, 0x90, KeyNumLock},
		{0x46, true, 0x03, KeyPause}, // Ctrl+Break
		{0x54, false, 0x2C, KeyPrintScreen},
		{0x47, false, 0x24, Keypad7}, // VK_HOME from keypad with NumLock off
		{0x47, true, 0x24, KeyHome},
		{0x1E, false, 0x41, KeyA},
	}
	for _, c := range cases {
		if h, ok := WinKeyToHID(c.scan, c.ext, c.vk); !ok || h != c.hid {
			t.Errorf("WinKeyToHID(%#02x,%v,%#02x) = %#02x,%v; want %#02x", c.scan, c.ext, c.vk, h, ok, c.hid)
		}
	}
	if _, ok := WinKeyToHID(0, false, 0xFFFF); ok {
		t.Error("WinKeyToHID(0,false,0xffff) should be unmapped")
	}
}

func TestOutOfRange(t *testing.T) {
	for _, k := range []uint16{0x80, 0xFF, 0x100, 0xFFFF, 0x34, 0x3F} {
		if h, ok := MacToHID(k); ok {
			t.Errorf("MacToHID(%#x) = %#x, want unmapped", k, h)
		}
	}
	for _, h := range []uint16{0, 0x01, 0x03, KeyF21, KeyF24, 0xE8, 0xFF, 0x100, 0xFFFF} {
		if k, ok := HIDToMac(h); ok {
			t.Errorf("HIDToMac(%#x) = %#x, want unmapped", h, k)
		}
	}
	for _, h := range []uint16{0, 0x01, KeyHelp, 0xE8, 0x100, 0xFFFF} {
		if s, e, ok := HIDToWin(h); ok {
			t.Errorf("HIDToWin(%#x) = %#x,%v, want unmapped", h, s, e)
		}
	}
	for _, s := range []uint16{0, 0x100, 0x1FF, 0xE100, 0xE200, 0xFFFF} {
		if h, ok := WinToHID(s, false); ok {
			t.Errorf("WinToHID(%#x,false) = %#x, want unmapped", s, h)
		}
		if h, ok := WinToHID(s, true); ok {
			t.Errorf("WinToHID(%#x,true) = %#x, want unmapped", s, h)
		}
	}
}

func TestIsModifier(t *testing.T) {
	for h := 0; h < 0x10000; h++ {
		want := h >= 0xE0 && h <= 0xE7
		if IsModifier(uint16(h)) != want {
			t.Errorf("IsModifier(%#x) = %v", h, !want)
		}
	}
	mods := []uint16{LeftCtrl, LeftShift, LeftAlt, LeftGUI, RightCtrl, RightShift, RightAlt, RightGUI}
	for i, m := range mods {
		if m != uint16(0xE0+i) {
			t.Errorf("modifier %d = %#x, want %#x", i, m, 0xE0+i)
		}
		if _, ok := HIDToMac(m); !ok {
			t.Errorf("modifier %#x missing on mac", m)
		}
		if _, _, ok := HIDToWin(m); !ok {
			t.Errorf("modifier %#x missing on windows", m)
		}
	}
}

// Keys the architecture requires to be usable in both directions between the
// two platforms (via primary entries or aliases).
func TestRequiredCoverage(t *testing.T) {
	var req []uint16
	for h := KeyA; h <= KeyCapsLock; h++ { // letters, digits, Enter..CapsLock, punctuation
		req = append(req, h)
	}
	for h := KeyF1; h <= KeyF12; h++ {
		req = append(req, h)
	}
	for h := KeyF13; h <= KeyF20; h++ {
		req = append(req, h)
	}
	for h := KeyPrintScreen; h <= KeypadPeriod; h++ { // nav cluster, arrows, keypad
		req = append(req, h)
	}
	req = append(req, KeyIntlBackslash, KeyApplication, KeypadEqual, KeyIntlRo, KeyIntlYen)
	for h := LeftCtrl; h <= RightGUI; h++ {
		req = append(req, h)
	}
	for _, h := range req {
		if _, ok := HIDToMac(h); !ok {
			t.Errorf("HID %#02x has no mac mapping", h)
		}
		if _, _, ok := HIDToWin(h); !ok {
			t.Errorf("HID %#02x has no windows mapping", h)
		}
	}
}

func TestNoAllocs(t *testing.T) {
	n := testing.AllocsPerRun(100, func() {
		MacToHID(0x00)
		HIDToMac(KeyA)
		WinToHID(0x1D, true)
		WinKeyToHID(0x45, false, 0x13)
		HIDToWin(KeyUp)
		HIDToWinVK(KeyPause)
		IsModifier(LeftCtrl)
	})
	if n != 0 {
		t.Errorf("lookups allocate: %v allocs/run", n)
	}
}

func TestWinRightShiftFromHook(t *testing.T) {
	cases := []struct {
		scan     uint16
		extended bool
		vk       uint16
		want     uint16
		ok       bool
	}{
		{0x36, false, 0xA1, RightShift, true}, // plain Right Shift
		{0x36, true, 0xA1, RightShift, true},  // Right Shift reported with LLKHF_EXTENDED
		{0x2A, false, 0xA0, LeftShift, true},  // plain Left Shift
		{0x2A, true, 0xA0, 0, false},          // fake Left Shift (E0 2A) still dropped
	}
	for _, c := range cases {
		got, ok := WinKeyToHID(c.scan, c.extended, c.vk)
		if got != c.want || ok != c.ok {
			t.Errorf("WinKeyToHID(%#x, %v, %#x) = %#x, %v; want %#x, %v", c.scan, c.extended, c.vk, got, ok, c.want, c.ok)
		}
	}
}
