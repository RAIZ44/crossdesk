//go:build darwin

package platform

import (
	"testing"
	"time"

	"github.com/RAIZ44/crossdesk/internal/keymap"
)

// Mac virtual keycodes used in tests.
const (
	kvkA            = 0x00
	kvkRightCommand = 0x36
	kvkCommand      = 0x37
	kvkShift        = 0x38
	kvkOption       = 0x3A
	kvkControl      = 0x3B
	kvkRightShift   = 0x3C
	kvkRightOption  = 0x3D
	kvkRightControl = 0x3E
	kvkFunction     = 0x3F
)

type recorder struct{ evs []Event }

func (r *recorder) h(e Event) { r.evs = append(r.evs, e) }

func (r *recorder) keys() []keyEdge {
	var out []keyEdge
	for _, e := range r.evs {
		if e.Type == EvKey {
			out = append(out, keyEdge{e.HID, e.Down})
		}
	}
	return out
}

func flagsEv(kc uint16, flags uint64) *rawEvent {
	return &rawEvent{kind: rawFlags, keycode: kc, flags: flags}
}

func expectKeys(t *testing.T, got []keyEdge, want ...keyEdge) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d edges %v, want %d %v", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("edge %d: got %+v, want %+v (all: %v)", i, got[i], want[i], got)
		}
	}
}

func TestFlagsChangedLeftRight(t *testing.T) {
	var tr translator
	tr.mods.reset(0)
	var r recorder

	// Left shift down, right shift down, left up, right up.
	tr.translate(flagsEv(kvkShift, cgFlagShift|nxDevLShift), r.h)
	tr.translate(flagsEv(kvkRightShift, cgFlagShift|nxDevLShift|nxDevRShift), r.h)
	tr.translate(flagsEv(kvkShift, cgFlagShift|nxDevRShift), r.h)
	tr.translate(flagsEv(kvkRightShift, 0), r.h)
	expectKeys(t, r.keys(),
		keyEdge{keymap.LeftShift, true},
		keyEdge{keymap.RightShift, true},
		keyEdge{keymap.LeftShift, false},
		keyEdge{keymap.RightShift, false},
	)
}

func TestFlagsChangedAllModifiers(t *testing.T) {
	cases := []struct {
		kc  uint16
		hid uint16
		f   uint64
	}{
		{kvkControl, keymap.LeftCtrl, cgFlagControl | nxDevLCtl},
		{kvkRightControl, keymap.RightCtrl, cgFlagControl | nxDevRCtl},
		{kvkShift, keymap.LeftShift, cgFlagShift | nxDevLShift},
		{kvkRightShift, keymap.RightShift, cgFlagShift | nxDevRShift},
		{kvkOption, keymap.LeftAlt, cgFlagAlternate | nxDevLAlt},
		{kvkRightOption, keymap.RightAlt, cgFlagAlternate | nxDevRAlt},
		{kvkCommand, keymap.LeftGUI, cgFlagCommand | nxDevLCmd},
		{kvkRightCommand, keymap.RightGUI, cgFlagCommand | nxDevRCmd},
	}
	for _, c := range cases {
		var tr translator
		var r recorder
		tr.translate(flagsEv(c.kc, c.f), r.h)
		tr.translate(flagsEv(c.kc, 0), r.h)
		expectKeys(t, r.keys(), keyEdge{c.hid, true}, keyEdge{c.hid, false})
	}
}

func TestFlagsChangedNoDeviceBits(t *testing.T) {
	// Synthetic keyboards may omit the device-dependent bits.
	var tr translator
	var r recorder
	tr.translate(flagsEv(kvkCommand, cgFlagCommand), r.h)
	tr.translate(flagsEv(kvkRightCommand, cgFlagCommand), r.h)
	tr.translate(flagsEv(kvkCommand, cgFlagCommand), r.h) // left released, right still held
	tr.translate(flagsEv(kvkRightCommand, 0), r.h)
	expectKeys(t, r.keys(),
		keyEdge{keymap.LeftGUI, true},
		keyEdge{keymap.RightGUI, true},
		keyEdge{keymap.LeftGUI, false},
		keyEdge{keymap.RightGUI, false},
	)
}

func TestFlagsChangedDuplicateIgnored(t *testing.T) {
	var tr translator
	var r recorder
	f := cgFlagControl | nxDevLCtl
	tr.translate(flagsEv(kvkControl, f), r.h)
	tr.translate(flagsEv(kvkControl, f), r.h) // repeated, no new edge
	expectKeys(t, r.keys(), keyEdge{keymap.LeftCtrl, true})
}

func TestCapsLockToggle(t *testing.T) {
	var tr translator
	tr.mods.reset(0)
	var r recorder
	tr.translate(flagsEv(kvkCapsLock, cgFlagAlphaShift), r.h) // on
	tr.translate(flagsEv(kvkCapsLock, cgFlagAlphaShift), r.h) // release, still on: nothing
	tr.translate(flagsEv(kvkCapsLock, 0), r.h)                // off
	expectKeys(t, r.keys(),
		keyEdge{keymap.KeyCapsLock, true}, keyEdge{keymap.KeyCapsLock, false},
		keyEdge{keymap.KeyCapsLock, true}, keyEdge{keymap.KeyCapsLock, false},
	)

	// Starting with Caps Lock already on: turning it off is one toggle.
	tr = translator{}
	tr.mods.reset(cgFlagAlphaShift)
	r = recorder{}
	tr.translate(flagsEv(kvkCapsLock, 0), r.h)
	expectKeys(t, r.keys(), keyEdge{keymap.KeyCapsLock, true}, keyEdge{keymap.KeyCapsLock, false})
}

func TestFnIgnored(t *testing.T) {
	var tr translator
	var r recorder
	tr.translate(flagsEv(kvkFunction, cgFlagSecondaryFn), r.h)
	tr.translate(flagsEv(kvkFunction, 0), r.h)
	expectKeys(t, r.keys())
}

func TestSweepReleasesMissedModifier(t *testing.T) {
	var tr translator
	var r recorder
	tr.translate(flagsEv(kvkCommand, cgFlagCommand|nxDevLCmd), r.h)
	// The Cmd-up flagsChanged was lost (tap disabled); the next key event
	// carries flags without Cmd.
	tr.translate(&rawEvent{kind: rawKey, keycode: kvkA, down: true, flags: 0x100}, r.h)
	expectKeys(t, r.keys(),
		keyEdge{keymap.LeftGUI, true},
		keyEdge{keymap.LeftGUI, false},
		keyEdge{keymap.KeyA, true},
	)

	// Held modifier with consistent flags is kept.
	tr = translator{}
	r = recorder{}
	f := cgFlagCommand | nxDevLCmd
	tr.translate(flagsEv(kvkCommand, f), r.h)
	tr.translate(&rawEvent{kind: rawKey, keycode: kvkA, down: true, flags: f}, r.h)
	expectKeys(t, r.keys(), keyEdge{keymap.LeftGUI, true}, keyEdge{keymap.KeyA, true})

	// A flagsChanged for one key also releases another whose bit vanished.
	tr = translator{}
	r = recorder{}
	tr.translate(flagsEv(kvkShift, cgFlagShift|nxDevLShift), r.h)
	tr.translate(flagsEv(kvkOption, cgFlagAlternate|nxDevLAlt), r.h)
	expectKeys(t, r.keys(),
		keyEdge{keymap.LeftShift, true},
		keyEdge{keymap.LeftAlt, true},
		keyEdge{keymap.LeftShift, false},
	)
}

func TestKeyAutorepeatAndUnknown(t *testing.T) {
	var tr translator
	var r recorder
	tr.translate(&rawEvent{kind: rawKey, keycode: kvkA, down: true}, r.h)
	tr.translate(&rawEvent{kind: rawKey, keycode: kvkA, down: true, autorepeat: true}, r.h)
	tr.translate(&rawEvent{kind: rawKey, keycode: kvkA, down: true, autorepeat: true}, r.h)
	tr.translate(&rawEvent{kind: rawKey, keycode: kvkA, down: false}, r.h)
	tr.translate(&rawEvent{kind: rawKey, keycode: 0x7F, down: true}, r.h) // unmapped
	tr.translate(&rawEvent{kind: rawKey, keycode: 0xFFFF, down: true}, r.h)
	// Auto-repeats are delivered (the receiver's OS does not repeat injected
	// keys), marked Repeat.
	expectKeys(t, r.keys(),
		keyEdge{keymap.KeyA, true}, keyEdge{keymap.KeyA, true}, keyEdge{keymap.KeyA, true},
		keyEdge{keymap.KeyA, false})
	wantRepeat := []bool{false, true, true, false}
	for i, e := range r.evs {
		if e.Repeat != wantRepeat[i] {
			t.Errorf("event %d: Repeat=%v, want %v (%+v)", i, e.Repeat, wantRepeat[i], e)
		}
	}
}

func TestKeyRepeatAccurateAfterMissedUp(t *testing.T) {
	// The key-up was missed (tap disabled by timeout, secure input...): a
	// fresh physical press must still be Repeat=false. macOS only sets the
	// autorepeat field on genuine repeats, and we report exactly that.
	var tr translator
	var r recorder
	tr.translate(&rawEvent{kind: rawKey, keycode: kvkA, down: true}, r.h)
	tr.translate(&rawEvent{kind: rawKey, keycode: kvkA, down: true}, r.h) // fresh press
	if len(r.evs) != 2 || r.evs[0].Repeat || r.evs[1].Repeat {
		t.Fatalf("fresh presses reported as repeats: %+v", r.evs)
	}
	// A key-up never carries Repeat, even if the raw field were set.
	r = recorder{}
	tr.translate(&rawEvent{kind: rawKey, keycode: kvkA, down: false, autorepeat: true}, r.h)
	if len(r.evs) != 1 || r.evs[0].Repeat || r.evs[0].Down {
		t.Fatalf("up: %+v", r.evs)
	}
}

func TestMouseTranslate(t *testing.T) {
	var tr translator
	var r recorder
	tr.translate(&rawEvent{kind: rawMove, x: 10, y: 20, dx: 1.5, dy: -2}, r.h)
	for n, want := range map[int32]Button{0: BtnLeft, 1: BtnRight, 2: BtnMiddle, 3: BtnBack, 4: BtnForward} {
		r.evs = r.evs[:1]
		tr.translate(&rawEvent{kind: rawButton, button: n, down: true}, r.h)
		if len(r.evs) != 2 || r.evs[1].Button != want || !r.evs[1].Down || r.evs[1].Type != EvButton {
			t.Fatalf("button %d: got %+v", n, r.evs)
		}
	}
	r.evs = r.evs[:1]
	tr.translate(&rawEvent{kind: rawButton, button: 7, down: true}, r.h)
	if len(r.evs) != 1 {
		t.Fatalf("button 7 should be ignored, got %+v", r.evs)
	}
	m := r.evs[0]
	if m.Type != EvMouseMove || m.X != 10 || m.Y != 20 || m.DX != 1.5 || m.DY != -2 {
		t.Fatalf("move: %+v", m)
	}
}

func TestScrollToWheel(t *testing.T) {
	cases := []struct {
		name   string
		r      rawEvent
		dx, dy float64
	}{
		// 1 Mac line = 40 units = 1 Windows line; 3 lines = 1 notch.
		{"wheel up one line", rawEvent{line1: 1}, 0, 40},
		{"wheel up three lines = one notch", rawEvent{line1: 3}, 0, 120},
		{"wheel down", rawEvent{line1: -2}, 0, -80},
		{"wheel left (axis2 +)", rawEvent{line2: 1}, -40, 0},
		{"fractional fallback", rawEvent{frac1: 0.5}, 0, 20},
		// Trackpad pixels: 100 px = 120 units ~= 100 px in a Windows app.
		{"trackpad 10px up", rawEvent{continuous: true, point1: 10, line1: 1}, 0, 12},
		{"trackpad 100px up", rawEvent{continuous: true, point1: 100}, 0, 120},
		{"trackpad right (axis2 -)", rawEvent{continuous: true, point2: -5}, 6, 0},
	}
	for _, c := range cases {
		dx, dy := scrollToWheel(&c.r)
		if dx != c.dx || dy != c.dy {
			t.Errorf("%s: got (%v,%v), want (%v,%v)", c.name, dx, dy, c.dx, c.dy)
		}
	}

	// Zero-delta scroll events (phase begin/end) are not reported.
	var tr translator
	var r recorder
	tr.translate(&rawEvent{kind: rawScroll, continuous: true}, r.h)
	if len(r.evs) != 0 {
		t.Fatalf("zero scroll reported: %+v", r.evs)
	}
}

func TestScrollAccum(t *testing.T) {
	near := func(a, b float64) bool { d := a - b; return d < 1e-9 && d > -1e-9 }
	var s scrollAccum
	// One Windows notch (120 units) up -> 3 lines, as a line-unit event.
	if o := s.add(0, 120); o != (scrollOut{lineV: 3}) {
		t.Fatalf("notch: %+v", o)
	}
	if o := s.add(0, -240); o != (scrollOut{lineV: -6}) {
		t.Fatalf("two notches down: %+v", o)
	}
	// Scroll right (+DX) -> macOS axis 2 negative.
	if o := s.add(120, 0); o != (scrollOut{lineH: -3}) {
		t.Fatalf("right: %+v", o)
	}
	// Precision-touchpad sized deltas become pixels: 30 units = 25 px.
	s = scrollAccum{}
	if o := s.add(0, 30); o != (scrollOut{pxV: 25}) {
		t.Fatalf("touchpad 30 units: %+v", o)
	}
	// Small deltas accumulate: 0.6 units = 0.5 px each.
	s = scrollAccum{}
	var total int32
	for i := 0; i < 4; i++ {
		o := s.add(0, 0.6)
		if o.lineV != 0 {
			t.Fatalf("fractional input posted lines: %+v", o)
		}
		total += o.pxV
	}
	if total != 2 || !near(s.rem1, 0) {
		t.Fatalf("accumulated %d px (rem %v), want 2", total, s.rem1)
	}
	// Reversal drops the remainder instead of eating the first opposite tick.
	s = scrollAccum{}
	s.add(0, 0.6) // +0.5 px remainder
	if o := s.add(0, -1.2); o.pxV != -1 {
		t.Fatalf("reversal: got %+v, want -1 px", o)
	}
	// Absurd values are clamped.
	s = scrollAccum{}
	if o := s.add(0, 1e30); o.lineV != maxScrollLines {
		t.Fatalf("clamp lines: %+v", o)
	}
	s = scrollAccum{}
	if o := s.add(0, -12345.5); o.pxV != -maxScrollPx {
		t.Fatalf("clamp px: %+v", o)
	}
	// Non-finite input is ignored.
	if o := s.add(nanf(), 0); o != (scrollOut{}) {
		t.Fatalf("NaN: %+v", o)
	}
}

// TestScrollCalibration pins the feel the constants are chosen for.
func TestScrollCalibration(t *testing.T) {
	// Mac trackpad -> Windows: a 300 px swipe is 360 units = 3 notches,
	// i.e. ~300 px in a Windows browser (not 30 notches / 3000 px).
	_, dy := scrollToWheel(&rawEvent{continuous: true, point1: 300})
	if dy != 360 {
		t.Fatalf("300 px swipe = %v units, want 360", dy)
	}
	// Windows notch -> Mac: three line-unit lines, the round trip of three
	// Mac wheel lines.
	if linesPerNotch != 3 {
		t.Fatalf("linesPerNotch = %v", linesPerNotch)
	}
	var s scrollAccum
	if o := s.add(0, 120); o.lineV != linesPerNotch {
		t.Fatalf("notch -> %+v", o)
	}
}

func TestScrollRoundTrip(t *testing.T) {
	// Captured trackpad pixels -> wheel units -> injected pixels.
	r := rawEvent{continuous: true, point1: 7, point2: -3}
	dx, dy := scrollToWheel(&r)
	var s scrollAccum
	if o := s.add(dx, dy); o != (scrollOut{pxV: 7, pxH: -3}) {
		t.Fatalf("trackpad round trip: got %+v, want 7,-3 px", o)
	}
	// Captured wheel lines -> wheel units -> injected lines.
	r = rawEvent{line1: -2, line2: 1}
	dx, dy = scrollToWheel(&r)
	if o := s.add(dx, dy); o != (scrollOut{lineV: -2, lineH: 1}) {
		t.Fatalf("wheel round trip: got %+v, want -2,1 lines", o)
	}
}

func TestMoveType(t *testing.T) {
	var b heldButtons
	if ty, _ := b.moveType(); ty != cgMouseMoved {
		t.Fatalf("idle: %d", ty)
	}
	b.set(2, true)
	if ty, btn := b.moveType(); ty != cgOtherMouseDragged || btn != 2 {
		t.Fatalf("middle: %d %d", ty, btn)
	}
	b.set(1, true)
	if ty, btn := b.moveType(); ty != cgRightMouseDragged || btn != 1 {
		t.Fatalf("right: %d %d", ty, btn)
	}
	b.set(0, true)
	if ty, btn := b.moveType(); ty != cgLeftMouseDragged || btn != 0 {
		t.Fatalf("left: %d %d", ty, btn)
	}
	b.set(0, false)
	b.set(1, false)
	b.set(2, false)
	b.set(4, true)
	if ty, btn := b.moveType(); ty != cgOtherMouseDragged || btn != 4 {
		t.Fatalf("forward: %d %d", ty, btn)
	}
	b.set(99, true) // ignored
	b.set(4, false)
	if b != 0 {
		t.Fatalf("state %b", b)
	}
}

func TestButtonEventType(t *testing.T) {
	cases := []struct {
		b    Button
		down bool
		ty   int
		n    int
	}{
		{BtnLeft, true, cgLeftMouseDown, 0},
		{BtnLeft, false, cgLeftMouseUp, 0},
		{BtnRight, true, cgRightMouseDown, 1},
		{BtnRight, false, cgRightMouseUp, 1},
		{BtnMiddle, true, cgOtherMouseDown, 2},
		{BtnBack, false, cgOtherMouseUp, 3},
		{BtnForward, true, cgOtherMouseDown, 4},
	}
	for _, c := range cases {
		ty, n, ok := buttonEventType(c.b, c.down)
		if !ok || ty != c.ty || n != c.n {
			t.Errorf("%v/%v: got %d %d %v", c.b, c.down, ty, n, ok)
		}
	}
	if _, _, ok := buttonEventType(0, true); ok {
		t.Error("button 0 accepted")
	}
	if _, _, ok := buttonEventType(42, true); ok {
		t.Error("button 42 accepted")
	}
}

func TestClickTracker(t *testing.T) {
	var c clickTracker
	t0 := time.Unix(1000, 0)
	iv := 500 * time.Millisecond
	p := Point{100, 100}
	if n := c.down(BtnLeft, p, t0, iv); n != 1 {
		t.Fatalf("first: %d", n)
	}
	if n := c.up(BtnLeft); n != 1 {
		t.Fatalf("first up: %d", n)
	}
	if n := c.down(BtnLeft, Point{102, 99}, t0.Add(200*time.Millisecond), iv); n != 2 {
		t.Fatalf("double: %d", n)
	}
	if n := c.up(BtnLeft); n != 2 {
		t.Fatalf("double up: %d", n)
	}
	if n := c.down(BtnLeft, p, t0.Add(400*time.Millisecond), iv); n != 3 {
		t.Fatalf("triple: %d", n)
	}
	// Too late.
	if n := c.down(BtnLeft, p, t0.Add(1000*time.Millisecond), iv); n != 1 {
		t.Fatalf("late: %d", n)
	}
	// Too far.
	if n := c.down(BtnLeft, Point{200, 100}, t0.Add(1100*time.Millisecond), iv); n != 1 {
		t.Fatalf("far: %d", n)
	}
	// Different button resets.
	if n := c.down(BtnRight, Point{200, 100}, t0.Add(1200*time.Millisecond), iv); n != 1 {
		t.Fatalf("other button: %d", n)
	}
	if n := c.up(BtnLeft); n != 1 {
		t.Fatalf("up of non-tracked button: %d", n)
	}
	// Clock going backwards never counts as a multi-click.
	if n := c.down(BtnRight, Point{200, 100}, t0, iv); n != 1 {
		t.Fatalf("backwards: %d", n)
	}
}

func TestInjectedModFlags(t *testing.T) {
	if f := injectedModFlags(0, false); f != 0 {
		t.Fatalf("none: %#x", f)
	}
	lcmd := uint8(1) << (keymap.LeftGUI - keymap.LeftCtrl)
	rshift := uint8(1) << (keymap.RightShift - keymap.LeftCtrl)
	f := injectedModFlags(lcmd|rshift, true)
	want := cgFlagCommand | nxDevLCmd | cgFlagShift | nxDevRShift | cgFlagAlphaShift
	if f != want {
		t.Fatalf("got %#x want %#x", f, want)
	}

	// Injected flags parse back to the same modifiers through capture.
	for i := uint16(0); i < 8; i++ {
		hid := keymap.LeftCtrl + i
		kc, ok := keymap.HIDToMac(hid)
		if !ok {
			t.Fatalf("no mac key for %#x", hid)
		}
		var tr translator
		var r recorder
		tr.translate(flagsEv(kc, injectedModFlags(1<<i, false)), r.h)
		tr.translate(flagsEv(kc, injectedModFlags(0, false)), r.h)
		expectKeys(t, r.keys(), keyEdge{hid, true}, keyEdge{hid, false})
	}
}

func TestKeyExtraFlags(t *testing.T) {
	if f := keyExtraFlags(0x7B); f != cgFlagNumericPad|cgFlagSecondaryFn {
		t.Errorf("left arrow: %#x", f)
	}
	if f := keyExtraFlags(0x7A); f != cgFlagSecondaryFn {
		t.Errorf("F1: %#x", f)
	}
	if f := keyExtraFlags(0x52); f != cgFlagNumericPad {
		t.Errorf("keypad 0: %#x", f)
	}
	if f := keyExtraFlags(kvkA); f != 0 {
		t.Errorf("A: %#x", f)
	}
}

func TestDedupeRects(t *testing.T) {
	a := Rect{0, 0, 1440, 900}
	b := Rect{1440, 0, 3360, 1080}
	got := dedupeRects([]Rect{a, b, a})
	if len(got) != 2 || got[0] != a || got[1] != b {
		t.Fatalf("got %v", got)
	}
}

func TestTranslateNoAlloc(t *testing.T) {
	var tr translator
	h := func(Event) {}
	evs := []rawEvent{
		{kind: rawMove, dx: 1},
		{kind: rawButton, button: 0, down: true},
		{kind: rawScroll, line1: 1},
		{kind: rawKey, keycode: kvkA, down: true},
		{kind: rawFlags, keycode: kvkShift, flags: cgFlagShift | nxDevLShift},
		{kind: rawFlags, keycode: kvkShift},
		{kind: rawKey, keycode: kvkA, down: true, autorepeat: true},
		{kind: rawSysDef, subtype: nxSubtypeAuxControlButtons, grabbed: true, data1: auxData1(nxKeytypeSoundUp, true, false)},
		{kind: rawSysDef, subtype: nxSubtypeAuxControlButtons, grabbed: true, data1: auxData1(nxKeytypeSoundUp, false, false)},
		{kind: rawFlags, keycode: kvkCapsLock, flags: cgFlagAlphaShift, capsRestore: true},
	}
	allocs := testing.AllocsPerRun(100, func() {
		for i := range evs {
			tr.translate(&evs[i], h)
		}
	})
	if allocs != 0 {
		t.Fatalf("translate allocates: %v allocs/run", allocs)
	}
}

// auxData1 builds an aux-control-button data1 the way macOS does.
func auxData1(nx int, down, repeat bool) int64 {
	state := int64(nxKeyStateUp)
	if down {
		state = nxKeyStateDown
	}
	d := int64(nx)<<16 | state<<8
	if repeat {
		d |= 1
	}
	return d
}

func sysEv(nx int, down, repeat, grabbed bool) *rawEvent {
	return &rawEvent{kind: rawSysDef, subtype: nxSubtypeAuxControlButtons, grabbed: grabbed,
		data1: auxData1(nx, down, repeat)}
}

func TestDecodeAuxKey(t *testing.T) {
	nx, down, rep, ok := decodeAuxKey(auxData1(nxKeytypeMute, true, true))
	if !ok || nx != nxKeytypeMute || !down || !rep {
		t.Fatalf("got %d %v %v %v", nx, down, rep, ok)
	}
	nx, down, rep, ok = decodeAuxKey(auxData1(nxKeytypeSoundDown, false, false))
	if !ok || nx != nxKeytypeSoundDown || down || rep {
		t.Fatalf("got %d %v %v %v", nx, down, rep, ok)
	}
	if _, _, _, ok := decodeAuxKey(0x00000C00); ok {
		t.Fatal("state 0xC accepted")
	}
}

func TestMediaKeysForwardedOnlyWhileGrabbed(t *testing.T) {
	var tr translator
	var r recorder
	// Not grabbed: the Mac handles its own volume keys; nothing reported.
	tr.translate(sysEv(nxKeytypeSoundUp, true, false, false), r.h)
	tr.translate(sysEv(nxKeytypeSoundUp, false, false, false), r.h)
	if len(r.evs) != 0 {
		t.Fatalf("ungrabbed media keys reported: %+v", r.evs)
	}
	// Grabbed: volume up / down / mute become HID key events, with repeats.
	tr.translate(sysEv(nxKeytypeSoundUp, true, false, true), r.h)
	tr.translate(sysEv(nxKeytypeSoundUp, true, true, true), r.h)
	tr.translate(sysEv(nxKeytypeSoundUp, false, false, true), r.h)
	tr.translate(sysEv(nxKeytypeSoundDown, true, false, true), r.h)
	tr.translate(sysEv(nxKeytypeSoundDown, false, false, true), r.h)
	tr.translate(sysEv(nxKeytypeMute, true, false, true), r.h)
	// The release arrives after the ungrab: still reported, since its press was.
	tr.translate(sysEv(nxKeytypeMute, false, false, false), r.h)
	expectKeys(t, r.keys(),
		keyEdge{keymap.KeyVolumeUp, true}, keyEdge{keymap.KeyVolumeUp, true}, keyEdge{keymap.KeyVolumeUp, false},
		keyEdge{keymap.KeyVolumeDown, true}, keyEdge{keymap.KeyVolumeDown, false},
		keyEdge{keymap.KeyMute, true}, keyEdge{keymap.KeyMute, false},
	)
	if r.evs[0].Repeat || !r.evs[1].Repeat || r.evs[2].Repeat {
		t.Fatalf("repeat flags wrong: %+v", r.evs[:3])
	}

	// Pressed before the grab: its repeats and release are not reported
	// (the handler never saw it go down).
	r = recorder{}
	tr.translate(sysEv(nxKeytypeSoundDown, true, false, false), r.h)
	tr.translate(sysEv(nxKeytypeSoundDown, true, true, true), r.h)
	tr.translate(sysEv(nxKeytypeSoundDown, false, false, true), r.h)
	// Brightness (2), play (16) and non-aux subtypes are never reported.
	tr.translate(sysEv(2, true, false, true), r.h)
	tr.translate(sysEv(16, true, false, true), r.h)
	tr.translate(&rawEvent{kind: rawSysDef, subtype: 7, grabbed: true, data1: auxData1(nxKeytypeSoundUp, true, false)}, r.h)
	if len(r.evs) != 0 {
		t.Fatalf("unexpected events: %+v", r.evs)
	}
}

func TestCapsLockRestoredWhileGrabbed(t *testing.T) {
	// Caps Lock is off at grab time. Each press while grabbed toggles the
	// system state (the event shows it on), the tap restores it to off, and
	// every press must still be reported as one toggle for the peer.
	var tr translator
	tr.mods.reset(0)
	var r recorder
	press := &rawEvent{kind: rawFlags, keycode: kvkCapsLock, flags: cgFlagAlphaShift, capsRestore: true, capsRestoreOn: false}
	tr.translate(press, r.h)
	// A flagsChanged generated by the restore itself (state off again).
	tr.translate(&rawEvent{kind: rawFlags, keycode: kvkCapsLock, flags: 0, capsRestore: true}, r.h)
	tr.translate(press, r.h)
	expectKeys(t, r.keys(),
		keyEdge{keymap.KeyCapsLock, true}, keyEdge{keymap.KeyCapsLock, false},
		keyEdge{keymap.KeyCapsLock, true}, keyEdge{keymap.KeyCapsLock, false},
	)
	if tr.mods.caps {
		t.Fatal("translator kept the toggled state the tap undid")
	}
	// Without a restore (IOKit unavailable) the plain toggle logic applies.
	tr = translator{}
	tr.mods.reset(0)
	r = recorder{}
	tr.translate(flagsEv(kvkCapsLock, cgFlagAlphaShift), r.h)
	tr.translate(flagsEv(kvkCapsLock, cgFlagAlphaShift), r.h)
	if len(r.keys()) != 2 || !tr.mods.caps {
		t.Fatalf("plain toggle: %v caps=%v", r.keys(), tr.mods.caps)
	}
}

func TestInjKeyStateRepeat(t *testing.T) {
	var s injKeyState
	// Regular key: first down fresh, second down a repeat, up, fresh again.
	if p := s.key(keymap.KeyA, true); p != (keyPlan{}) {
		t.Fatalf("first down: %+v", p)
	}
	if p := s.key(keymap.KeyA, true); p != (keyPlan{repeat: true}) {
		t.Fatalf("second down should be a repeat: %+v", p)
	}
	if p := s.key(keymap.KeyA, false); p != (keyPlan{}) {
		t.Fatalf("up: %+v", p)
	}
	if p := s.key(keymap.KeyA, true); p.repeat {
		t.Fatalf("down after up marked repeat: %+v", p)
	}
	s.key(keymap.KeyA, false)
	// Modifier repeats are dropped; flags track the held modifier.
	if p := s.key(keymap.LeftShift, true); p != (keyPlan{flagsChanged: true}) {
		t.Fatalf("shift down: %+v", p)
	}
	if p := s.key(keymap.LeftShift, true); !p.skip {
		t.Fatalf("shift repeat not skipped: %+v", p)
	}
	if s.flags()&cgFlagShift == 0 {
		t.Fatal("shift not in flags")
	}
	s.key(keymap.LeftShift, false)
	if s.flags()&cgFlagShift != 0 {
		t.Fatal("shift still in flags")
	}
	// Caps Lock: a held (repeating) Caps Lock toggles exactly once.
	s.key(keymap.KeyCapsLock, true)
	if p := s.key(keymap.KeyCapsLock, true); !p.skip {
		t.Fatalf("caps repeat not skipped: %+v", p)
	}
	s.key(keymap.KeyCapsLock, false)
	if !s.caps || s.flags()&cgFlagAlphaShift == 0 {
		t.Fatal("caps should be on after one tap")
	}
	s.key(keymap.KeyCapsLock, true)
	s.key(keymap.KeyCapsLock, false)
	if s.caps {
		t.Fatal("caps should be off after two taps")
	}
	// Media keys become media posts; repeats are marked; stray ups skipped.
	if p := s.key(keymap.KeyMute, false); !p.skip {
		t.Fatalf("stray media up: %+v", p)
	}
	if p := s.key(keymap.KeyVolumeUp, true); p != (keyPlan{media: true, nx: nxKeytypeSoundUp}) {
		t.Fatalf("volume up: %+v", p)
	}
	if p := s.key(keymap.KeyVolumeUp, true); p != (keyPlan{media: true, nx: nxKeytypeSoundUp, repeat: true}) {
		t.Fatalf("volume up repeat: %+v", p)
	}
	if p := s.key(keymap.KeyVolumeUp, false); p != (keyPlan{media: true, nx: nxKeytypeSoundUp}) {
		t.Fatalf("volume up release: %+v", p)
	}
	if p := s.key(keymap.KeyVolumeDown, true); p.nx != nxKeytypeSoundDown || !p.media {
		t.Fatalf("volume down: %+v", p)
	}
	if got := s.keys.list(); len(got) != 1 || got[0] != keymap.KeyVolumeDown {
		t.Fatalf("held keys: %v", got)
	}
}

func TestKeySet(t *testing.T) {
	var k keySet
	for _, h := range []uint16{0, 63, 64, 0xE7, 255} {
		k.set(h, true)
	}
	k.set(300, true) // out of range: ignored
	if k.has(300) || !k.has(63) || !k.has(64) || !k.has(255) || k.has(1) {
		t.Fatal("membership wrong")
	}
	if got := k.list(); len(got) != 5 || got[0] != 0 || got[4] != 255 {
		t.Fatalf("list: %v", got)
	}
	k.set(64, false)
	if k.has(64) {
		t.Fatal("clear failed")
	}
}

func TestMediaTables(t *testing.T) {
	for _, m := range mediaKeys {
		if h, ok := mediaHID(m.nx); !ok || h != m.hid {
			t.Errorf("mediaHID(%d) = %#x %v", m.nx, h, ok)
		}
		if n, ok := mediaNXKey(m.hid); !ok || n != m.nx {
			t.Errorf("mediaNXKey(%#x) = %d %v", m.hid, n, ok)
		}
		if _, ok := keymap.HIDToMac(m.hid); !ok {
			t.Errorf("HID %#x has no Mac keycode; InjectKey would reject it", m.hid)
		}
	}
	if isMediaHID(keymap.KeyA) {
		t.Error("KeyA is not a media key")
	}
}
