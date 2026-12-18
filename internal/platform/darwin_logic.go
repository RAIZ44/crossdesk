//go:build darwin

package platform

// Pure-Go pieces of the macOS implementation: translating raw tap data into
// Events and computing what to inject. Nothing in this file touches cgo, so
// it is unit tested without any OS permissions (darwin_logic_test.go).

import (
	"math"
	"time"

	"github.com/RAIZ44/crossdesk/internal/keymap"
)

// CGEventFlags bits (CoreGraphics CGEventTypes.h).
const (
	cgFlagAlphaShift  uint64 = 0x00010000 // Caps Lock is on
	cgFlagShift       uint64 = 0x00020000
	cgFlagControl     uint64 = 0x00040000
	cgFlagAlternate   uint64 = 0x00080000 // Option
	cgFlagCommand     uint64 = 0x00100000
	cgFlagNumericPad  uint64 = 0x00200000
	cgFlagSecondaryFn uint64 = 0x00800000
)

// Device-dependent modifier bits carried in the low bits of CGEventFlags
// (IOKit IOLLEvent.h NX_DEVICE*KEYMASK). They are the only way to tell left
// from right modifiers in a flagsChanged event.
const (
	nxDevLCtl   uint64 = 0x00000001
	nxDevLShift uint64 = 0x00000002
	nxDevRShift uint64 = 0x00000004
	nxDevLCmd   uint64 = 0x00000008
	nxDevRCmd   uint64 = 0x00000010
	nxDevLAlt   uint64 = 0x00000020
	nxDevRAlt   uint64 = 0x00000040
	nxDevRCtl   uint64 = 0x00002000

	nxDevAll = nxDevLCtl | nxDevLShift | nxDevRShift | nxDevLCmd | nxDevRCmd | nxDevLAlt | nxDevRAlt | nxDevRCtl
)

// CGEventType values used for injection (CGEventTypes.h).
const (
	cgLeftMouseDown     = 1
	cgLeftMouseUp       = 2
	cgRightMouseDown    = 3
	cgRightMouseUp      = 4
	cgMouseMoved        = 5
	cgLeftMouseDragged  = 6
	cgRightMouseDragged = 7
	cgOtherMouseDown    = 25
	cgOtherMouseUp      = 26
	cgOtherMouseDragged = 27
)

// Scroll calibration: the ONE place that relates macOS scroll units to the
// wire's wheel units (platform.Event: 120 == one Windows wheel notch).
//
// Reference points:
//   - Windows: one notch (120 units) scrolls 3 lines, which browsers and most
//     apps render as ~100 px. So 1 px of content ~= 1.2 wheel units, and one
//     Windows "line" is 40 units.
//   - macOS: a classic wheel reports whole lines (kCGScrollWheelEventDeltaAxis*,
//     already including the system's wheel acceleration); a line-unit scroll
//     event scrolls one "line" in the app (~40 px in WebKit/Chromium).
//     Trackpads / Magic Mouse report pixels (kCGScrollWheelEventPointDeltaAxis*).
//
// Capture (Mac -> wire):
//   - continuous (trackpad) pixels * wheelPerPixel: a 100 px swipe on the Mac
//     becomes 120 units, i.e. ~100 px in a typical Windows app.
//   - wheel lines * wheelPerLine: 1 Mac line = 40 units = 1 Windows line, so
//     three Mac wheel lines make one Windows notch.
//
// Injection (wire -> Mac):
//   - a per-axis value that is a whole number of lines (multiples of 40: every
//     classic Windows notch is 120 = 3 lines) is posted as a LINE-unit event, so
//     Mac apps treat it like a real wheel (one Windows notch = 3 Mac lines).
//   - anything else (precision touchpads, free-spinning / high-resolution
//     wheels, Mac trackpads) is posted as PIXEL-unit events at the inverse
//     rate (units / wheelPerPixel), carrying fractional remainders.
//
// A Mac-to-Mac round trip is the identity in both units.
const (
	wheelPerLine  = 40.0 // wheel units per macOS scroll line (= one Windows line)
	wheelPerPixel = 1.2  // wheel units per pixel (120 units ~= 100 px)
	linesPerNotch = 120.0 / wheelPerLine
	// maxScrollPx / maxScrollLines bound one injected scroll event (protects
	// against absurd values from the wire, which are float32).
	maxScrollPx    = 10000
	maxScrollLines = maxScrollPx / 40
)

// clickSlop is how far (in points) the cursor may move between presses and
// still count as a multi-click.
const clickSlop = 5.0

// Mac virtual keycodes the logic needs directly.
const kvkCapsLock = 0x39

// NSEventTypeSystemDefined aux-control-button events (subtype 8) carry media
// keys: data1 = key<<16 | state<<8 | repeat, where state 0xA is down and 0xB
// is up (IOKit ev_keymap.h NX_KEYTYPE_*).
const (
	nxSubtypeAuxControlButtons = 8

	nxKeytypeSoundUp   = 0
	nxKeytypeSoundDown = 1
	nxKeytypeMute      = 7

	nxKeyStateDown = 0xA
	nxKeyStateUp   = 0xB
)

// mediaKeys pairs the media keys we forward with their HID usages. Only
// these have a Keyboard-page usage; the rest (play/pause, brightness, ...)
// are suppressed while grabbed but not forwarded.
var mediaKeys = [...]struct {
	nx  int
	hid uint16
}{
	{nxKeytypeSoundUp, keymap.KeyVolumeUp},
	{nxKeytypeSoundDown, keymap.KeyVolumeDown},
	{nxKeytypeMute, keymap.KeyMute},
}

// mediaHID maps an NX_KEYTYPE_* to its HID usage.
func mediaHID(nx int) (uint16, bool) {
	for _, m := range mediaKeys {
		if m.nx == nx {
			return m.hid, true
		}
	}
	return 0, false
}

// mediaNXKey maps a HID usage to the NX_KEYTYPE_* macOS uses to inject it.
func mediaNXKey(hid uint16) (int, bool) {
	for _, m := range mediaKeys {
		if m.hid == hid {
			return m.nx, true
		}
	}
	return 0, false
}

func isMediaHID(hid uint16) bool {
	_, ok := mediaNXKey(hid)
	return ok
}

// decodeAuxKey splits an aux-control-button data1 into its NX key type,
// down/up and repeat flag. ok is false for states other than down/up.
func decodeAuxKey(data1 int64) (nx int, down, repeat, ok bool) {
	nx = int((data1 >> 16) & 0xFFFF)
	switch (data1 & 0xFF00) >> 8 {
	case nxKeyStateDown:
		down = true
	case nxKeyStateUp:
	default:
		return 0, false, false, false
	}
	return nx, down, data1&1 != 0, true
}

// keySet is a set of HID usages below 256 (the Keyboard page range).
type keySet [4]uint64

func (k *keySet) has(hid uint16) bool {
	return hid < 256 && k[hid>>6]&(1<<(hid&63)) != 0
}

func (k *keySet) set(hid uint16, on bool) {
	if hid >= 256 {
		return
	}
	if on {
		k[hid>>6] |= 1 << (hid & 63)
	} else {
		k[hid>>6] &^= 1 << (hid & 63)
	}
}

// list returns the members in ascending order.
func (k *keySet) list() []uint16 {
	var out []uint16
	for hid := uint16(0); hid < 256; hid++ {
		if k.has(hid) {
			out = append(out, hid)
		}
	}
	return out
}

// rawEvent mirrors C.msEvent in Go types.
type rawEvent struct {
	kind       int32
	button     int32
	down       bool
	keycode    uint16
	autorepeat bool
	continuous bool
	grabbed    bool // grab flag when the tap saw the event
	// capsRestore is true on a Caps Lock flagsChanged while grabbed when the
	// tap restores the Mac's lock state to capsRestoreOn right after it.
	capsRestore   bool
	capsRestoreOn bool
	subtype       int32 // rawSysDef: NSEvent subtype
	data1         int64 // rawSysDef: NSEvent data1
	flags         uint64
	x, y          float64
	dx, dy        float64
	line1         float64 // vertical lines, + = up
	line2         float64 // horizontal lines, + = LEFT
	point1        float64 // vertical pixels
	point2        float64 // horizontal pixels, + = LEFT
	frac1         float64
	frac2         float64
}

// rawEvent.kind values; must match the MS_EV_* enum in darwin_bridge.h.
const (
	rawNone   = 0
	rawMove   = 1
	rawButton = 2
	rawScroll = 3
	rawKey    = 4
	rawFlags  = 5
	rawSysDef = 6 // aux control buttons (media keys)
)

// modBits describes one of the eight modifiers, indexed by HID - LeftCtrl.
type modBits struct {
	generic uint64 // device-independent family bit
	dev     uint64 // device-dependent side bit
}

var modTable = [8]modBits{
	{cgFlagControl, nxDevLCtl},   // LeftCtrl
	{cgFlagShift, nxDevLShift},   // LeftShift
	{cgFlagAlternate, nxDevLAlt}, // LeftAlt
	{cgFlagCommand, nxDevLCmd},   // LeftGUI
	{cgFlagControl, nxDevRCtl},   // RightCtrl
	{cgFlagShift, nxDevRShift},   // RightShift
	{cgFlagAlternate, nxDevRAlt}, // RightAlt
	{cgFlagCommand, nxDevRCmd},   // RightGUI
}

// maxEdges bounds the key edges a single raw event can produce: CapsLock
// down+up plus a release of all eight modifiers.
const maxEdges = 10

type keyEdge struct {
	hid  uint16
	down bool
}

// modState tracks which physical modifiers we have reported as held, so
// flagsChanged events can be turned into per-key down/up edges.
type modState struct {
	held uint8 // bit i = modifier HID LeftCtrl+i reported down
	caps bool  // last reported Caps Lock state
}

// reset forgets held modifiers and adopts the current Caps Lock state so the
// first toggle after Start is reported correctly.
//
// While grabbed the tap restores the Mac's Caps Lock state after each press
// (so the Mac's own lock and LED never change); see translator.translate,
// which then re-adopts the restored state so the next press is again seen as
// a change.
func (m *modState) reset(flags uint64) {
	m.held = 0
	m.caps = flags&cgFlagAlphaShift != 0
}

// flagsChanged handles a flagsChanged event for keycode with the new flags,
// writing resulting edges to out and returning how many.
//
// macOS sends one flagsChanged per modifier transition, with the keycode of
// the key that changed. Whether it went down or up is derived from the
// device-dependent bit for that key. Some synthetic keyboards (remote
// desktop tools, some virtual HID drivers) omit the device bits; then we
// fall back to the family bit and our own state (toggle while the family is
// still active, release when it clears).
//
// Caps Lock is a toggle: macOS reports a flagsChanged when the lock state
// changes (on the press that turns it on and the press that turns it off,
// nothing on release). Each change is reported as a full down+up tap so the
// receiving OS toggles exactly once.
func (m *modState) flagsChanged(keycode uint16, flags uint64, out *[maxEdges]keyEdge) int {
	n := 0
	if keycode == kvkCapsLock {
		caps := flags&cgFlagAlphaShift != 0
		if caps != m.caps {
			m.caps = caps
			out[n] = keyEdge{keymap.KeyCapsLock, true}
			out[n+1] = keyEdge{keymap.KeyCapsLock, false}
			n += 2
		}
	} else if hid, ok := keymap.MacToHID(keycode); ok && keymap.IsModifier(hid) {
		i := hid - keymap.LeftCtrl
		mb := modTable[i]
		bit := uint8(1) << i
		held := m.held&bit != 0
		var down bool
		switch {
		case flags&mb.generic == 0:
			down = false
		case flags&nxDevAll != 0:
			down = flags&mb.dev != 0
		default:
			down = !held
		}
		if down != held {
			if down {
				m.held |= bit
			} else {
				m.held &^= bit
			}
			out[n] = keyEdge{hid, down}
			n++
		}
	}
	return n + m.sweep(flags, out, n)
}

// sweep releases modifiers we believe are held but that flags say are not,
// recovering from a missed flagsChanged (e.g. while the tap was disabled by a
// timeout). It never invents a press. Edges are written from out[start].
func (m *modState) sweep(flags uint64, out *[maxEdges]keyEdge, start int) int {
	if m.held == 0 {
		return 0
	}
	n := 0
	haveDev := flags&nxDevAll != 0
	for i := uint16(0); i < 8; i++ {
		bit := uint8(1) << i
		if m.held&bit == 0 {
			continue
		}
		mb := modTable[i]
		if flags&mb.generic == 0 || (haveDev && flags&mb.dev == 0) {
			m.held &^= bit
			if start+n < len(out) {
				out[start+n] = keyEdge{keymap.LeftCtrl + i, false}
				n++
			}
		}
	}
	return n
}

// translator turns raw tap events into platform Events. It is only used on
// the tap thread.
type translator struct {
	mods  modState
	media keySet // media keys whose down we delivered (so their up follows)
}

// translate delivers the Events for r to h. It never allocates.
func (t *translator) translate(r *rawEvent, h Handler) {
	switch r.kind {
	case rawMove:
		h(Event{Type: EvMouseMove, X: r.x, Y: r.y, DX: r.dx, DY: r.dy})
	case rawButton:
		if b, ok := buttonFromCG(r.button); ok {
			h(Event{Type: EvButton, X: r.x, Y: r.y, Button: b, Down: r.down})
		}
	case rawScroll:
		dx, dy := scrollToWheel(r)
		if dx != 0 || dy != 0 {
			h(Event{Type: EvScroll, X: r.x, Y: r.y, DX: dx, DY: dy})
		}
	case rawKey:
		var edges [maxEdges]keyEdge
		n := t.mods.sweep(r.flags, &edges, 0)
		emitEdges(h, edges[:n])
		hid, ok := keymap.MacToHID(r.keycode)
		if !ok || keymap.IsModifier(hid) {
			return
		}
		// Auto-repeats are delivered (marked): neither OS auto-repeats
		// injected key-downs, so the receiver needs them. macOS sets the
		// autorepeat field only on genuine repeats of a held key.
		h(Event{Type: EvKey, HID: hid, Down: r.down, Repeat: r.down && r.autorepeat})
	case rawFlags:
		var edges [maxEdges]keyEdge
		n := t.mods.flagsChanged(r.keycode, r.flags, &edges)
		if r.keycode == kvkCapsLock && r.capsRestore {
			// The tap puts the Mac's lock state back right after this
			// event; adopt it so the next press is seen as a change again.
			t.mods.caps = r.capsRestoreOn
		}
		emitEdges(h, edges[:n])
	case rawSysDef:
		t.handleMedia(r, h)
	}
}

// handleMedia handles a media key (aux control button). Media keys only matter
// for forwarding: a press is reported only while grabbed (the Mac handles it
// itself otherwise), and a release only if its press was reported, so the
// handler never sees a stray up or a repeat of a key it never saw go down.
func (t *translator) handleMedia(r *rawEvent, h Handler) {
	if r.subtype != nxSubtypeAuxControlButtons {
		return
	}
	nx, down, repeat, ok := decodeAuxKey(r.data1)
	if !ok {
		return
	}
	hid, ok := mediaHID(nx)
	if !ok {
		return
	}
	held := t.media.has(hid)
	switch {
	case !down:
		if !held {
			return
		}
		t.media.set(hid, false)
	case !r.grabbed:
		return
	case repeat:
		if !held {
			return // held since before the grab: its press was never reported
		}
	default:
		t.media.set(hid, true)
	}
	h(Event{Type: EvKey, HID: hid, Down: down, Repeat: down && repeat})
}

func emitEdges(h Handler, edges []keyEdge) {
	for _, e := range edges {
		h(Event{Type: EvKey, HID: e.hid, Down: e.down})
	}
}

// buttonFromCG maps kCGMouseEventButtonNumber to a Button. macOS numbers
// buttons 0 left, 1 right, 2 middle, 3 back, 4 forward (the conventional
// USB HID button order); higher buttons are not forwarded.
func buttonFromCG(n int32) (Button, bool) {
	switch n {
	case 0:
		return BtnLeft, true
	case 1:
		return BtnRight, true
	case 2:
		return BtnMiddle, true
	case 3:
		return BtnBack, true
	case 4:
		return BtnForward, true
	}
	return 0, false
}

// buttonToCG returns the CGMouseButton number for b.
func buttonToCG(b Button) (int, bool) {
	switch b {
	case BtnLeft:
		return 0, true
	case BtnRight:
		return 1, true
	case BtnMiddle:
		return 2, true
	case BtnBack:
		return 3, true
	case BtnForward:
		return 4, true
	}
	return 0, false
}

// buttonEventType returns the CGEventType for pressing/releasing b.
func buttonEventType(b Button, down bool) (cgType, cgButton int, ok bool) {
	n, ok := buttonToCG(b)
	if !ok {
		return 0, 0, false
	}
	switch {
	case n == 0 && down:
		return cgLeftMouseDown, n, true
	case n == 0:
		return cgLeftMouseUp, n, true
	case n == 1 && down:
		return cgRightMouseDown, n, true
	case n == 1:
		return cgRightMouseUp, n, true
	case down:
		return cgOtherMouseDown, n, true
	default:
		return cgOtherMouseUp, n, true
	}
}

// heldButtons is a bitset of injected buttons held down (bit = CG number).
type heldButtons uint8

func (h *heldButtons) set(cgButton int, down bool) {
	if cgButton < 0 || cgButton > 7 {
		return
	}
	if down {
		*h |= 1 << cgButton
	} else {
		*h &^= 1 << cgButton
	}
}

// moveType picks the event type for a motion event given held buttons:
// macOS apps expect *Dragged events (with the dragging button's number) while
// a button is down, and drags would not work with plain MouseMoved.
func (h heldButtons) moveType() (cgType, cgButton int) {
	switch {
	case h&1 != 0:
		return cgLeftMouseDragged, 0
	case h&2 != 0:
		return cgRightMouseDragged, 1
	case h != 0:
		for i := 2; i < 8; i++ {
			if h&(1<<i) != 0 {
				return cgOtherMouseDragged, i
			}
		}
	}
	return cgMouseMoved, 0
}

// clickTracker computes kCGMouseEventClickState for injected presses.
// macOS apps recognise double/triple clicks only from this field, which real
// hardware events get from the window server but synthesized ones do not.
type clickTracker struct {
	btn   Button
	count int64
	at    time.Time
	pos   Point
}

// down records a press and returns its click count.
func (c *clickTracker) down(b Button, pos Point, now time.Time, interval time.Duration) int64 {
	if c.count > 0 && b == c.btn && now.Sub(c.at) <= interval && now.Sub(c.at) >= 0 &&
		math.Abs(pos.X-c.pos.X) <= clickSlop && math.Abs(pos.Y-c.pos.Y) <= clickSlop {
		c.count++
	} else {
		c.count = 1
	}
	c.btn, c.at, c.pos = b, now, pos
	return c.count
}

// up returns the click count to put on the release of b (the same as its
// press, as on real hardware).
func (c *clickTracker) up(b Button) int64 {
	if c.count > 0 && b == c.btn {
		return c.count
	}
	return 1
}

// scrollToWheel converts a raw scroll event to wheel units (120 = notch)
// with platform sign conventions: DY > 0 = scroll up, DX > 0 = scroll
// right. macOS axis 1 is vertical with + = up (after natural scrolling,
// i.e. what apps see); axis 2 is horizontal with + = LEFT, hence the
// negation. See the scroll calibration constants for the scale.
func scrollToWheel(r *rawEvent) (dx, dy float64) {
	if r.continuous {
		// Trackpad / Magic Mouse: precise pixel deltas.
		return -r.point2 * wheelPerPixel, r.point1 * wheelPerPixel
	}
	// Classic wheel: integer line deltas (already including macOS wheel
	// acceleration); fall back to the fractional field when the integer one
	// rounds to zero.
	l1, l2 := r.line1, r.line2
	if l1 == 0 {
		l1 = r.frac1
	}
	if l2 == 0 {
		l2 = r.frac2
	}
	return -l2 * wheelPerLine, l1 * wheelPerLine
}

// scrollOut is what to inject for one InjectScroll call: a line-unit event
// (lineV, lineH) and/or a pixel-unit event (pxV, pxH). Vertical + = up,
// horizontal in the macOS axis-2 sign (+ = left).
type scrollOut struct {
	lineV, lineH int32
	pxV, pxH     int32
}

// scrollAccum converts injected wheel units to macOS scroll events: whole
// lines as line units (wheel-like input) and everything else as pixels,
// carrying fractional pixel remainders so slow smooth scrolling from the
// peer is not lost. A direction reversal drops the stale remainder.
type scrollAccum struct {
	rem1, rem2 float64 // pixel remainders: vertical, horizontal (macOS axis 2 sign)
}

// add returns the scroll events to inject for wheel units (dx, dy).
func (s *scrollAccum) add(dx, dy float64) scrollOut {
	var o scrollOut
	o.lineV, o.pxV = scrollAxis(&s.rem1, dy)
	o.lineH, o.pxH = scrollAxis(&s.rem2, -dx)
	return o
}

// scrollAxis splits one axis's wheel units into whole lines (if the value
// is an exact number of lines, as every classic wheel notch is) or pixels.
func scrollAxis(rem *float64, units float64) (lines, px int32) {
	if units == 0 || math.IsNaN(units) || math.IsInf(units, 0) {
		return 0, 0
	}
	if l := units / wheelPerLine; l == math.Trunc(l) {
		return clampScroll(l, maxScrollLines), 0
	}
	return 0, accumAxis(rem, units/wheelPerPixel)
}

func clampScroll(v, limit float64) int32 {
	if v > limit {
		v = limit
	} else if v < -limit {
		v = -limit
	}
	return int32(v)
}

func accumAxis(rem *float64, v float64) int32 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	if (v > 0 && *rem < 0) || (v < 0 && *rem > 0) {
		*rem = 0
	}
	*rem += v
	whole := math.Trunc(*rem)
	*rem -= whole
	return clampScroll(whole, maxScrollPx)
}

// injKeyState tracks what InjectKey has pressed, to build modifier flags and
// to tell auto-repeats from fresh presses.
type injKeyState struct {
	mods uint8  // bit i = HID LeftCtrl+i held
	caps bool   // Caps Lock state we have toggled to
	keys keySet // non-modifier keys (incl. Caps Lock, media keys) held
}

// keyPlan says how to post one InjectKey call.
type keyPlan struct {
	skip         bool // post nothing
	flagsChanged bool // post as flagsChanged (modifiers, Caps Lock)
	repeat       bool // a down for a key already held: mark autorepeat
	media        bool // post as a media key (NX key type nx)
	nx           int
}

// key updates the state for InjectKey(hid, down) and returns what to post.
// Per the platform contract a down for a key already injected down is an
// auto-repeat. Modifier repeats are dropped (macOS never repeats modifiers),
// as are Caps Lock repeats (they must not toggle again) and releases of media
// keys we never pressed.
func (s *injKeyState) key(hid uint16, down bool) keyPlan {
	if nx, ok := mediaNXKey(hid); ok {
		held := s.keys.has(hid)
		if !down && !held {
			return keyPlan{skip: true}
		}
		s.keys.set(hid, down)
		return keyPlan{media: true, nx: nx, repeat: down && held}
	}
	switch {
	case keymap.IsModifier(hid):
		bit := uint8(1) << (hid - keymap.LeftCtrl)
		if down && s.mods&bit != 0 {
			return keyPlan{skip: true}
		}
		if down {
			s.mods |= bit
		} else {
			s.mods &^= bit
		}
		return keyPlan{flagsChanged: true}
	case hid == keymap.KeyCapsLock:
		// The peer sends a down+up tap per toggle. Synthesized events carry
		// the lock flag on what we post; whether the system's own Caps Lock
		// state (and its LED) follows is up to macOS.
		if down && s.keys.has(hid) {
			return keyPlan{skip: true}
		}
		s.keys.set(hid, down)
		if down {
			s.caps = !s.caps
		}
		return keyPlan{flagsChanged: true}
	}
	repeat := down && s.keys.has(hid)
	s.keys.set(hid, down)
	return keyPlan{repeat: repeat}
}

// flags returns the CGEventFlags for the injected modifier / Caps state.
func (s *injKeyState) flags() uint64 { return injectedModFlags(s.mods, s.caps) }

// injectedModFlags returns CGEventFlags for the set of injected modifiers
// (bit i = HID LeftCtrl+i) and Caps Lock, including the device-dependent
// side bits that real keyboards set.
func injectedModFlags(held uint8, caps bool) uint64 {
	var f uint64
	for i := 0; i < 8; i++ {
		if held&(1<<i) != 0 {
			f |= modTable[i].generic | modTable[i].dev
		}
	}
	if caps {
		f |= cgFlagAlphaShift
	}
	return f
}

// keyExtraFlags returns flag bits macOS hardware sets on particular keys:
// NumericPad for keypad keys and arrows, SecondaryFn for arrows, F-keys and
// the navigation cluster. Some apps (and the text system for arrow keys)
// look at these.
func keyExtraFlags(kc uint16) uint64 {
	switch kc {
	case 0x7B, 0x7C, 0x7D, 0x7E: // arrows
		return cgFlagNumericPad | cgFlagSecondaryFn
	case 0x7A, 0x78, 0x63, 0x76, 0x60, 0x61, 0x62, 0x64, 0x65, 0x6D, 0x67, 0x6F, // F1-F12
		0x69, 0x6B, 0x71, 0x6A, 0x40, 0x4F, 0x50, 0x5A, // F13-F20
		0x72, 0x73, 0x74, 0x75, 0x77, 0x79: // Help, Home, PgUp, FwdDel, End, PgDn
		return cgFlagSecondaryFn
	case 0x41, 0x43, 0x45, 0x47, 0x4B, 0x4C, 0x4E, 0x51, // keypad . * + Clear / Enter - =
		0x52, 0x53, 0x54, 0x55, 0x56, 0x57, 0x58, 0x59, 0x5B, 0x5C, // keypad 0-9
		0x5F: // JIS keypad comma
		return cgFlagNumericPad
	}
	return 0
}

// dedupeRects drops exact duplicates (mirrored displays report the same
// bounds) while keeping order.
func dedupeRects(rs []Rect) []Rect {
	out := rs[:0]
	for _, r := range rs {
		dup := false
		for _, o := range out {
			if o == r {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, r)
		}
	}
	return out
}

func finite(v ...float64) bool {
	for _, f := range v {
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return false
		}
	}
	return true
}
