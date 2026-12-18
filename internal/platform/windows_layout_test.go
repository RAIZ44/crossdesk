//go:build windows

package platform

import (
	"errors"
	"os"
	"testing"
	"unsafe"

	"github.com/RAIZ44/crossdesk/internal/keymap"
)

// The layouts are also asserted at compile time (windows_sys.go); this test
// documents the expected values and reports them readably if they drift.
func TestWinStructLayouts(t *testing.T) {
	is64 := unsafe.Sizeof(uintptr(0)) == 8
	pick := func(a, b uintptr) uintptr {
		if is64 {
			return a
		}
		return b
	}
	checks := []struct {
		name      string
		got, want uintptr
	}{
		{"sizeof(INPUT)", unsafe.Sizeof(winInput{}), pick(40, 28)},
		{"offsetof(INPUT.union)", unsafe.Offsetof(winInput{}.mi), pick(8, 4)},
		{"sizeof(MOUSEINPUT)", unsafe.Sizeof(winMouseInput{}), pick(32, 24)},
		{"sizeof(KEYBDINPUT)", unsafe.Sizeof(winKeybdInput{}), pick(24, 16)},
		{"sizeof(MSLLHOOKSTRUCT)", unsafe.Sizeof(winMSLLHookStruct{}), pick(32, 24)},
		{"offsetof(MSLLHOOKSTRUCT.dwExtraInfo)", unsafe.Offsetof(winMSLLHookStruct{}.dwExtraInfo), pick(24, 20)},
		{"sizeof(KBDLLHOOKSTRUCT)", unsafe.Sizeof(winKBDLLHookStruct{}), pick(24, 20)},
		{"sizeof(MSG)", unsafe.Sizeof(winMSG{}), pick(48, 32)},
		{"sizeof(MONITORINFO)", unsafe.Sizeof(winMonitorInfo{}), 40},
		{"sizeof(POINT)", unsafe.Sizeof(winPoint{}), 8},
		{"sizeof(RECT)", unsafe.Sizeof(winRECT{}), 16},
		{"sizeof(WNDCLASSEXW)", unsafe.Sizeof(winWndClassEx{}), pick(80, 48)},
		{"offsetof(WNDCLASSEXW.hInstance)", unsafe.Offsetof(winWndClassEx{}.hInstance), pick(24, 20)},
		{"offsetof(WNDCLASSEXW.lpszClassName)", unsafe.Offsetof(winWndClassEx{}.lpszClassName), pick(64, 40)},
		{"sizeof(LASTINPUTINFO)", unsafe.Sizeof(winLastInputInfo{}), 8},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d", c.name, c.got, c.want)
		}
	}
}

// The keyboard view of the INPUT union must put dwExtraInfo where
// KEYBDINPUT has it, not where MOUSEINPUT has it.
func TestWinInputKeyboardView(t *testing.T) {
	var in winInput
	in.typ = winInputKeyboard
	k := in.ki()
	k.wVk, k.wScan, k.dwFlags, k.dwExtraInfo = 0x41, 0x1E, winKeyEventFScanCode, winInjectMagic
	base := uintptr(unsafe.Pointer(&in))
	if off := uintptr(unsafe.Pointer(&k.dwExtraInfo)) - base; off != unsafe.Offsetof(in.mi)+unsafe.Offsetof(winKeybdInput{}.dwExtraInfo) {
		t.Fatalf("ki.dwExtraInfo at offset %d", off)
	}
	if in.mi.dx != 0x1E0041 { // wVk | wScan<<16 viewed as LONG dx
		t.Fatalf("ki not aliasing mi: dx=%#x", in.mi.dx)
	}
}

// TestWinSmoke exercises the real APIs. It needs an interactive desktop and
// touches the clipboard, so it only runs with CROSSDESK_WIN_SMOKE=1.
func TestWinSmoke(t *testing.T) {
	if os.Getenv("CROSSDESK_WIN_SMOKE") != "1" {
		t.Skip("set CROSSDESK_WIN_SMOKE=1 on an interactive Windows desktop")
	}
	pl, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer pl.Close()
	ds, err := pl.Displays()
	if err != nil || len(ds) == 0 {
		t.Fatalf("Displays: %v %v", ds, err)
	}
	pos, err := pl.CursorPos()
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan Event, 1024)
	if err := pl.Start(func(e Event) {
		select {
		case events <- e:
		default:
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := pl.WarpCursor(pos); err != nil {
		t.Fatal(err)
	}
	if err := pl.MoveCursor(pos); err != nil {
		t.Fatal(err)
	}
	// Our own injection must not be reported (physical input during the
	// test could legitimately show up, so this only logs).
	for len(events) > 0 {
		t.Logf("event observed during injection: %+v", <-events)
	}
	old, err := pl.ClipboardText()
	if err != nil {
		t.Fatal(err)
	}
	defer pl.SetClipboardText(old)
	if err := pl.SetClipboardText("crossdesk\ntest ✓"); err != nil {
		t.Fatal(err)
	}
	got, err := pl.ClipboardText()
	if err != nil || got != "crossdesk\r\ntest ✓" {
		t.Fatalf("clipboard round trip: %q %v", got, err)
	}
	_ = pl.IsKeyDown(keymap.KeyC)
	_ = pl.IsKeyDown(keymap.Keypad7)
	for i := 0; i < 2; i++ {
		if err := pl.SetGrab(true, pos); err != nil && !errors.Is(err, ErrElevatedForeground) {
			t.Fatal(err)
		}
		if err := pl.SetGrab(false, pos); err != nil {
			t.Fatal(err)
		}
		if err := pl.WarpCursor(pos); err != nil {
			t.Fatal(err)
		}
	}
	if err := pl.Close(); err != nil {
		t.Fatal(err)
	}
	if err := pl.Close(); err != nil {
		t.Fatal("second Close:", err)
	}
}
