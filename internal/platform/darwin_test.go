//go:build darwin

package platform

import (
	"errors"
	"testing"

	"github.com/RAIZ44/crossdesk/internal/keymap"
)

// TestDarwinSmoke exercises the cgo paths that need no privacy permission
// and have no visible side effects: no tap, no injection, no clipboard.
func TestDarwinSmoke(t *testing.T) {
	p, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if p.OS() != "darwin" {
		t.Fatalf("OS = %q", p.OS())
	}
	if ds, err := p.Displays(); err != nil {
		t.Logf("Displays: %v (no window server session?)", err)
	} else {
		for _, d := range ds {
			if d.W() <= 0 || d.H() <= 0 {
				t.Errorf("degenerate display %+v", d)
			}
		}
	}
	if _, err := p.CursorPos(); err != nil {
		t.Logf("CursorPos: %v", err)
	}
	if err := p.Start(nil); err == nil {
		t.Error("Start(nil) succeeded")
	}
	// SetGrab(false) is unconditional (re-associates the mouse, shows the
	// cursor only if we hid it) and idempotent; on an idle platform it has
	// no visible effect.
	for i := 0; i < 2; i++ {
		if err := p.SetGrab(false, Point{}); err != nil {
			t.Errorf("SetGrab(false) on idle platform: %v", err)
		}
	}
	// IsKeyDown: read-only queries. Unknown keys, Caps Lock (reported as an
	// instantaneous tap) and media keys (not queryable) are always false.
	for _, hid := range []uint16{0xFFFF, keymap.KeyCapsLock, keymap.KeyVolumeUp, keymap.KeyMute} {
		if p.IsKeyDown(hid) {
			t.Errorf("IsKeyDown(%#x) = true", hid)
		}
	}
	_ = p.IsKeyDown(keymap.KeyA) // must not crash; value depends on the user
	sr, ok := p.(SecureInputReporter)
	if !ok {
		t.Fatal("darwin platform does not implement SecureInputReporter")
	}
	if sr.SecureInputEnabled() {
		err := secureInputError()
		if !errors.Is(err, ErrSecureInput) {
			t.Errorf("secure input on but secureInputError() = %v", err)
		}
		t.Logf("secure input is on: %v", err)
	} else if err := secureInputError(); err != nil {
		t.Logf("secure input turned on during the test: %v", err)
	}
	if err := p.InjectScroll(nanf(), 0); err == nil {
		t.Error("InjectScroll(NaN) accepted")
	}
	if err := p.InjectKey(0xFFFF, true); err == nil {
		t.Error("InjectKey(unknown) accepted")
	}
	if err := p.InjectButton(Button(99), true); err == nil {
		t.Error("InjectButton(99) accepted")
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if err := p.MoveCursor(Point{1, 1}); err == nil {
		t.Error("MoveCursor after Close succeeded")
	}
	if err := p.Start(func(Event) {}); err == nil {
		t.Error("Start after Close succeeded")
	}
}

func nanf() float64 {
	zero := 0.0
	return zero / zero
}
