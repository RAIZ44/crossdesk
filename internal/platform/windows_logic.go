package platform

// Platform-independent pieces of the Windows implementation: translating raw
// low-level-hook data into Events, choosing SendInput fields, coordinate
// normalization and clipboard text conversion.
//
// This file deliberately has NO build tag (the "windows_" prefix is not a
// GOOS suffix, so the go tool does not restrict it) so that its unit tests
// (windows_logic_test.go) run on every OS, including the macOS machine the
// Windows binary is cross-compiled on. Everything here is pure computation;
// all syscalls live in the //go:build windows files. Identifiers are
// prefixed "win" to stay clear of the other platform files.

import (
	"math"
	"unicode/utf16"

	"github.com/RAIZ44/crossdesk/internal/keymap"
)

// WindowsUIPIHint is a user-facing note the CLI can print on Windows.
//
// User Interface Privilege Isolation (UIPI) stops a normal-integrity process
// from injecting input into, or observing input destined for, windows of a
// higher-integrity (elevated / "Run as administrator") process: SendInput
// silently drops the events (and neither its return value nor GetLastError
// says why), and low-level hooks stop seeing input while such a window has
// focus. The secure desktop (UAC prompts, Ctrl+Alt+Del, the lock screen) is
// unreachable regardless of elevation.
const WindowsUIPIHint = "note: Windows blocks Crossdesk from controlling or observing " +
	"windows of programs running as administrator (Task Manager, installers, admin " +
	"consoles) unless Crossdesk itself is run as administrator; UAC prompts, the lock " +
	"screen and Ctrl+Alt+Del can never be controlled remotely"

// Window messages delivered to a WH_MOUSE_LL hook in wParam (WinUser.h).
// Low-level hooks never receive the *DBLCLK variants.
const (
	winWMMouseMove   = 0x0200
	winWMLButtonDown = 0x0201
	winWMLButtonUp   = 0x0202
	winWMRButtonDown = 0x0204
	winWMRButtonUp   = 0x0205
	winWMMButtonDown = 0x0207
	winWMMButtonUp   = 0x0208
	winWMMouseWheel  = 0x020A
	winWMXButtonDown = 0x020B
	winWMXButtonUp   = 0x020C
	winWMMouseHWheel = 0x020E
)

// HIWORD(mouseData) values for WM_XBUTTON* and MOUSEEVENTF_X*.
const (
	winXButton1 = 0x0001
	winXButton2 = 0x0002
)

// MSLLHOOKSTRUCT.flags and KBDLLHOOKSTRUCT.flags bits.
const (
	winLLMHFInjected        = 0x00000001
	winLLMHFLowerILInjected = 0x00000002

	winLLKHFExtended        = 0x00000001
	winLLKHFLowerILInjected = 0x00000002
	winLLKHFInjected        = 0x00000010
	winLLKHFAltDown         = 0x00000020
	winLLKHFUp              = 0x00000080
)

// VK_PACKET: synthetic key events carrying a Unicode character in scanCode
// (SendInput with KEYEVENTF_UNICODE, used by on-screen keyboards, IMEs and
// automation tools). They are not physical keys and have no HID usage.
const winVKPacket = 0xE7

// MOUSEINPUT.dwFlags.
const (
	winMouseEventFMove        = 0x0001
	winMouseEventFLeftDown    = 0x0002
	winMouseEventFLeftUp      = 0x0004
	winMouseEventFRightDown   = 0x0008
	winMouseEventFRightUp     = 0x0010
	winMouseEventFMiddleDown  = 0x0020
	winMouseEventFMiddleUp    = 0x0040
	winMouseEventFXDown       = 0x0080
	winMouseEventFXUp         = 0x0100
	winMouseEventFWheel       = 0x0800
	winMouseEventFHWheel      = 0x1000
	winMouseEventFVirtualDesk = 0x4000
	winMouseEventFAbsolute    = 0x8000
)

// KEYBDINPUT.dwFlags.
const (
	winKeyEventFExtendedKey = 0x0001
	winKeyEventFKeyUp       = 0x0002
	winKeyEventFScanCode    = 0x0008
)

// winInjectMagic is stored in dwExtraInfo of every event Crossdesk injects
// with SendInput. The system copies it into MSLLHOOKSTRUCT/KBDLLHOOKSTRUCT
// .dwExtraInfo, which is how the hooks recognise (and skip) our own events.
// It fits in 32 bits so it is identical on 386. ("MSHR")
const winInjectMagic = 0x4D534852

// winCoordLimit bounds coordinates accepted from callers so that all later
// int32 arithmetic is overflow-free (real virtual desktops are far smaller).
const winCoordLimit = 1 << 30

// winRect is a display rectangle in virtual-desktop pixels; Max is exclusive.
type winRect struct{ minX, minY, maxX, maxY int32 }

func (r winRect) empty() bool { return r.maxX <= r.minX || r.maxY <= r.minY }

// winPack / winUnpack store a pixel position in one atomic uint64.
func winPack(x, y int32) uint64 { return uint64(uint32(x))<<32 | uint64(uint32(y)) }

func winUnpack(v uint64) (x, y int32) { return int32(uint32(v >> 32)), int32(uint32(v)) }

// winRoundPoint converts a native-unit Point to the pixel that contains it
// (floor, matching Rect's exclusive Max: X=1919.7 is still in a 1920-wide
// display). It rejects NaN, infinities and absurd magnitudes.
func winRoundPoint(p Point) (x, y int32, ok bool) {
	// The comparisons are false for NaN, so NaN is rejected too.
	if !(p.X > -winCoordLimit && p.X < winCoordLimit && p.Y > -winCoordLimit && p.Y < winCoordLimit) {
		return 0, 0, false
	}
	return int32(math.Floor(p.X)), int32(math.Floor(p.Y)), true
}

func winClampI32(v, lo, hi int32) int32 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// winNearest returns the index of the non-empty rect nearest to (x,y) (0
// distance if it contains the point) and the nearest point inside it, or -1.
func winNearest(x, y int32, rects []winRect) (idx int, cx, cy int32) {
	idx = -1
	var best int64
	for i, r := range rects {
		if r.empty() {
			continue
		}
		px := winClampI32(x, r.minX, r.maxX-1)
		py := winClampI32(y, r.minY, r.maxY-1)
		dx, dy := int64(px)-int64(x), int64(py)-int64(y)
		d := dx*dx + dy*dy
		if idx < 0 || d < best {
			idx, best, cx, cy = i, d, px, py
			if d == 0 {
				break
			}
		}
	}
	return idx, cx, cy
}

// winClamp returns the nearest pixel inside some display (the point itself if
// it is already inside one, or if no displays are known).
func winClamp(x, y int32, rects []winRect) (int32, int32) {
	i, cx, cy := winNearest(x, y, rects)
	if i < 0 {
		return x, y
	}
	return cx, cy
}

// winParkFor returns where to physically pin the cursor while grabbed: the
// center of the display containing (or nearest to) the requested park point.
//
// The core asks to park at the crossing point, which lies ON a screen edge.
// MSLLHOOKSTRUCT.pt is clamped to the desktop, so motion further into the
// edge would read as zero delta; pinning at the display center leaves room
// for motion in every direction. The cursor is hidden while grabbed and is
// put back at the requested point on ungrab, so this is not observable.
func winParkFor(x, y int32, rects []winRect) (int32, int32) {
	i, _, _ := winNearest(x, y, rects)
	if i < 0 {
		return x, y
	}
	r := rects[i]
	return int32((int64(r.minX) + int64(r.maxX)) / 2), int32((int64(r.minY) + int64(r.maxY)) / 2)
}

// winNormAbs maps a virtual-desktop pixel to SendInput's absolute 0..65535
// range for MOUSEEVENTF_ABSOLUTE|MOUSEEVENTF_VIRTUALDESK, where 0 is the
// left/top and 65535 the right/bottom end of the virtual screen (origin =
// SM_X/YVIRTUALSCREEN, size = SM_CX/CYVIRTUALSCREEN).
//
// The commonly quoted n = d*65535/(size-1) lands on a pixel boundary and,
// under the system's inverse pixel = floor(n*size/65536), is off by one for
// many pixels (d=1 on a 1920-wide desktop gives n=34, which maps back to 0).
// Aiming at the CENTER of the pixel, n = floor((d+0.5)*65536/size), maps back
// exactly under that inverse for any size below 32768 and also under the
// alternative round(n*(size-1)/65535); the tests check both. Out-of-range
// pixels are clamped to the edges.
func winNormAbs(px, origin, size int32) int32 {
	if size <= 1 {
		return 0
	}
	d := int64(px) - int64(origin)
	if d <= 0 {
		d = 0
	} else if d >= int64(size) {
		d = int64(size) - 1
	}
	n := (2*d + 1) * 65536 / (2 * int64(size))
	if n > 65535 {
		n = 65535
	}
	return int32(n)
}

// winWheelLimit bounds a single scroll request (about 8700 notches).
const winWheelLimit = 1 << 20

// winWheelStep adds d (wheel units, possibly fractional) to the accumulator
// and returns the whole units to inject now, keeping the fractional remainder
// so that streams of small trackpad deltas are not lost to truncation.
func winWheelStep(acc *float64, d float64) int32 {
	if math.IsNaN(d) || math.IsInf(d, 0) {
		return 0
	}
	if d > winWheelLimit {
		d = winWheelLimit
	} else if d < -winWheelLimit {
		d = -winWheelLimit
	}
	a := *acc + d
	if math.IsNaN(a) || math.Abs(a) > 2*winWheelLimit {
		a = d // corrupt accumulator: start over
	}
	n := math.Trunc(a) // toward zero: the remainder keeps a's sign
	*acc = a - n
	return int32(n)
}

// winHiWordSigned returns the signed high word of a mouseData DWORD
// (GET_WHEEL_DELTA_WPARAM semantics).
func winHiWordSigned(v uint32) int16 { return int16(uint16(v >> 16)) }

// winGrabView is the grab state as seen by one hook invocation.
type winGrabView struct {
	on           bool
	baseX, baseY int32 // where the cursor was when Windows computed this move's pt (see winGrabTrack)
	repX, repY   int32 // the park point reported to the handler (what the core asked for)
}

// winMouseToEvent translates one WH_MOUSE_LL notification (already known not
// to be one of our own injections). injected reports LLMHF_INJECTED or
// LLMHF_LOWER_IL_INJECTED. lastX/lastY is the previous cursor position.
// It returns the event to deliver (if any) and the new "last" position.
//
// Grabbed moves: delta = pt - base, where base is the position Windows
// computed pt from (normally the park point: the hook suppresses the move, so
// the cursor stays pinned; winGrabTrack picks it); reported X,Y is the
// requested park point. Ungrabbed moves: delta = pt - last; the
// reported position is pt clamped into the known displays, which is where the
// system will actually put the cursor.
func winMouseToEvent(msg uint32, x, y int32, data uint32, injected bool, g winGrabView,
	lastX, lastY int32, rects []winRect) (ev Event, deliver bool, nx, ny int32) {
	nx, ny = lastX, lastY
	if g.on {
		ev.X, ev.Y = float64(g.repX), float64(g.repY)
	} else {
		cx, cy := winClamp(x, y, rects)
		ev.X, ev.Y = float64(cx), float64(cy)
	}
	switch msg {
	case winWMMouseMove:
		ev.Type = EvMouseMove
		if g.on {
			ev.DX = float64(x) - float64(g.baseX)
			ev.DY = float64(y) - float64(g.baseY)
			// A notification at its base carries no motion (e.g. a
			// system-generated move after our own re-park).
			return ev, ev.DX != 0 || ev.DY != 0, nx, ny
		}
		ev.DX = float64(x) - float64(lastX)
		ev.DY = float64(y) - float64(lastY)
		nx, ny = int32(ev.X), int32(ev.Y)
		if injected && ev.DX == 0 && ev.DY == 0 {
			// Zero-length synthetic moves (some tools, and possibly cursor
			// repositioning on some Windows builds) are not user motion.
			return ev, false, nx, ny
		}
		return ev, true, nx, ny
	case winWMLButtonDown, winWMLButtonUp:
		ev.Type, ev.Button, ev.Down = EvButton, BtnLeft, msg == winWMLButtonDown
	case winWMRButtonDown, winWMRButtonUp:
		ev.Type, ev.Button, ev.Down = EvButton, BtnRight, msg == winWMRButtonDown
	case winWMMButtonDown, winWMMButtonUp:
		ev.Type, ev.Button, ev.Down = EvButton, BtnMiddle, msg == winWMMButtonDown
	case winWMXButtonDown, winWMXButtonUp:
		ev.Type, ev.Down = EvButton, msg == winWMXButtonDown
		switch uint16(data >> 16) {
		case winXButton1:
			ev.Button = BtnBack
		case winXButton2:
			ev.Button = BtnForward
		default:
			return ev, false, nx, ny
		}
	case winWMMouseWheel:
		// Positive = wheel rotated forward, away from the user = scroll up,
		// which is exactly the Event convention (DY > 0 = up).
		ev.Type = EvScroll
		ev.DY = float64(winHiWordSigned(data))
		if ev.DY == 0 {
			return ev, false, nx, ny
		}
	case winWMMouseHWheel:
		// Positive = tilted right = scroll right (DX > 0 = right).
		ev.Type = EvScroll
		ev.DX = float64(winHiWordSigned(data))
		if ev.DX == 0 {
			return ev, false, nx, ny
		}
	default:
		return ev, false, nx, ny
	}
	return ev, true, nx, ny
}

// winKeyToEvent translates one WH_KEYBOARD_LL notification (already known not
// to be one of our own injections) to an EvKey. Unmappable codes, VK_PACKET
// Unicode injections and the keyboard's "fake shift"/AltGr-fake-Ctrl codes
// (which keymap rejects) are dropped.
func winKeyToEvent(vk, scan, flags uint32) (Event, bool) {
	if vk == winVKPacket || vk > 0xFFFF || scan > 0xFFFF {
		return Event{}, false
	}
	hid, ok := keymap.WinKeyToHID(uint16(scan), flags&winLLKHFExtended != 0, uint16(vk))
	if !ok {
		return Event{}, false
	}
	return Event{Type: EvKey, HID: hid, Down: flags&winLLKHFUp == 0}, true
}

// winKeyInputFor chooses the KEYBDINPUT fields to inject a HID usage.
//
// Most keys are injected by scancode (KEYEVENTF_SCANCODE, wVk ignored) so the
// receiving keyboard layout decides the character. Keys keymap lists in
// HIDToWinVK (Pause, NumLock, PrintScreen, volume, IME on/off) are injected
// by virtual key instead; wScan and KEYEVENTF_EXTENDEDKEY are still filled in
// from HIDToWin, as a real keyboard would report them, because some
// consumers look at the scancode too and the extended flag selects e.g.
// VK_SNAPSHOT's E0 37 form.
func winKeyInputFor(hid uint16, down bool) (vk, scan uint16, flags uint32, ok bool) {
	s, ext, sok := keymap.HIDToWin(hid)
	if v, vok := keymap.HIDToWinVK(hid); vok {
		vk = v
		if sok {
			scan = s
		}
	} else if sok {
		scan = s
		flags = winKeyEventFScanCode
	} else {
		return 0, 0, 0, false
	}
	if sok && ext {
		flags |= winKeyEventFExtendedKey
	}
	if !down {
		flags |= winKeyEventFKeyUp
	}
	return vk, scan, flags, true
}

// winButtonInput returns MOUSEINPUT dwFlags and mouseData for a button edge.
func winButtonInput(b Button, down bool) (flags, data uint32, ok bool) {
	pick := func(d, u uint32) uint32 {
		if down {
			return d
		}
		return u
	}
	switch b {
	case BtnLeft:
		flags = pick(winMouseEventFLeftDown, winMouseEventFLeftUp)
	case BtnRight:
		flags = pick(winMouseEventFRightDown, winMouseEventFRightUp)
	case BtnMiddle:
		flags = pick(winMouseEventFMiddleDown, winMouseEventFMiddleUp)
	case BtnBack:
		flags, data = pick(winMouseEventFXDown, winMouseEventFXUp), winXButton1
	case BtnForward:
		flags, data = pick(winMouseEventFXDown, winMouseEventFXUp), winXButton2
	default:
		return 0, 0, false
	}
	return flags, data, true
}

// winEncodeClipboard converts UTF-8 text to NUL-terminated UTF-16 for
// CF_UNICODETEXT. Per the wire convention the Windows receiver turns lone
// "\n" into "\r\n" (existing "\r\n" pairs are kept). NUL characters are
// dropped because they would terminate the clipboard string early. Invalid
// UTF-8 bytes become U+FFFD.
func winEncodeClipboard(s string) []uint16 {
	out := make([]uint16, 0, len(s)+len(s)/16+1)
	var prev rune
	for _, r := range s {
		switch {
		case r == 0:
			continue
		case r == '\n' && prev != '\r':
			out = append(out, '\r', '\n')
		default:
			out = utf16.AppendRune(out, r)
		}
		prev = r
	}
	return append(out, 0)
}

// winDecodeUTF16 converts clipboard UTF-16 to UTF-8, stopping at the first
// NUL. Unpaired surrogates become U+FFFD. Text is returned as-is (CRLF kept);
// the receiving side normalizes line endings.
func winDecodeUTF16(u []uint16) string {
	for i, c := range u {
		if c == 0 {
			u = u[:i]
			break
		}
	}
	return string(utf16.Decode(u))
}

// ---- Grabbed motion and the warp race (pure state; used by the hook) ----

// winXY is a pixel position in virtual-desktop coordinates.
type winXY struct{ x, y int32 }

func winDist2(a, b winXY) int64 {
	dx, dy := int64(a.x)-int64(b.x), int64(a.y)-int64(b.y)
	return dx*dx + dy*dy
}

// winNearestBase returns the candidate nearest to pt (the first one on a
// tie). cands must not be empty.
func winNearestBase(pt winXY, cands []winXY) winXY {
	best := cands[0]
	bd := winDist2(pt, best)
	for _, c := range cands[1:] {
		if d := winDist2(pt, c); d < bd {
			best, bd = c, d
		}
	}
	return best
}

// winOffParkRefresh is how many consecutive grabbed moves may find the
// cursor away from the park point before the display layout is assumed to
// have changed (e.g. the park point's monitor was removed, so SetCursorPos
// keeps landing on a clamped point) and a refresh is requested.
const winOffParkRefresh = 3

// winGrabTrack is the hook thread's state for grabbed motion.
//
// While grabbed, every physical move is suppressed, so the cursor should sit
// at the park point and pt - park would be the motion. Two things break that
// assumption, and both used to turn into huge fake deltas:
//
//   - Something else moves the cursor (an app calling SetCursorPos, "snap to
//     default button", a monitor being removed). GetCursorPos inside a
//     low-level hook returns the position BEFORE the move being reported, so
//     measuring every move against it (instead of the cached park point)
//     gives the true delta; the cursor is then pinned again.
//   - The warp race: the system computes pt (old position + motion) before it
//     calls the hook. A warp done outside a hook callback (the grab's own
//     SetCursorPos, WarpCursor) can land between the two, and that one event
//     arrives with a pt based on the pre-warp position. Only one event can
//     be in flight per warp (the system waits for the hook before computing
//     the next), so every position the cursor was warped away from since the
//     previous move is a candidate base, and the candidate nearest to pt is
//     the one the system used: real per-event motion is tiny compared with
//     the distance between the candidates (edge to display center).
type winGrabTrack struct {
	epoch    uint64 // grab epoch this state belongs to
	base     winXY  // where the previous move left the cursor
	haveBase bool
	offPark  int // consecutive moves that found the cursor away from park
}

// move handles one grabbed WM_MOUSEMOVE. pt is the hook's point; cur is
// GetCursorPos as of the hook call (curOK=false if it failed); park is the
// pin point; warps are the positions the cursor was warped away from since
// the previous move. It returns the base to subtract from pt, whether the
// cursor must be pinned to park again, and whether the display layout looks
// stale.
func (t *winGrabTrack) move(pt, cur winXY, curOK bool, park winXY, warps []winXY) (base winXY, repin, refresh bool) {
	if !curOK {
		cur = park
		if t.haveBase {
			cur = t.base
		}
	}
	var buf [5]winXY
	cands := append(buf[:0], cur)
	if t.haveBase && t.base != cur {
		cands = append(cands, t.base)
	}
	// Park is always a candidate: right after the grab, GetCursorPos can
	// still return the crossing point while pt was already computed from
	// park. Measured from the edge, that move becomes a half-screen jump
	// that throws the cursor straight back across the seam.
	if park != cur && (!t.haveBase || park != t.base) {
		cands = append(cands, park)
	}
	for _, w := range warps {
		if w != cur && len(cands) < len(buf) {
			cands = append(cands, w)
		}
	}
	base = winNearestBase(pt, cands)
	repin = curOK && cur != park
	if repin {
		t.offPark++
		if t.offPark >= winOffParkRefresh {
			refresh = true
			t.offPark = 0
		}
		t.base = park
	} else {
		t.offPark = 0
		t.base = cur
	}
	t.haveBase = true
	return base, repin, refresh
}

// winUngrabbedStale decides whether an ungrabbed move that follows one or
// more warps (positions in warps) was computed by the system from a pre-warp
// position. Such an event must be suppressed: letting it through would move
// the cursor back next to where it was warped away from (e.g. to the display
// center right after an ungrab). base is the position pt was computed from.
func winUngrabbedStale(pt, cur winXY, warps []winXY) (base winXY, stale bool) {
	var buf [4]winXY
	cands := append(buf[:0], cur)
	for _, w := range warps {
		if w != cur && len(cands) < len(buf) {
			cands = append(cands, w)
		}
	}
	base = winNearestBase(pt, cands)
	return base, base != cur
}

// ---- Key auto-repeat ----

// winRepeatMaxGap bounds the time between a key-down and its next typematic
// repeat: the longest Windows keyboard delay is about 1s (SPI_GETKEYBOARDDELAY
// 3) and the slowest repeat rate about 2.5/s, plus slack for timestamps.
const winRepeatMaxGap = 1500 // ms

// winKeyRepeat decides whether a key-down (virtual key vk at event time t)
// is an OS auto-repeat. Low-level hooks carry no repeat flag. wasDown is
// whether the key was already down before this event: while not grabbed the
// asynchronous key state read inside the hook (before the system processes
// the event), while grabbed our own held set (suppressed keys do not update
// the async state). The typematic repeat always belongs to the most recently
// pressed key and follows its previous down within winRepeatMaxGap, which
// keeps a fresh press reported as fresh even when an earlier key-up was never
// seen (Win+L, Ctrl+Alt+Del and the secure desktop swallow key-ups).
func winKeyRepeat(wasDown bool, vk, lastVK, t, lastT uint32, haveLast bool) bool {
	return wasDown && haveLast && vk == lastVK && t-lastT <= winRepeatMaxGap
}

// ---- Hook watchdog ----

const (
	winWatchdogTickMS = 250  // watchdog sampling period
	winHookSilenceMS  = 1000 // hooks must have been silent this long
	winWatchdogSlack  = 50   // ms of timestamp tolerance
)

// winWatchdog detects hooks that stopped receiving input while grabbed:
// Windows silently removes a low-level hook whose callback exceeded
// LowLevelHooksTimeout, and UIPI hides input destined for an elevated window
// from a non-elevated hook. Either way the grab would keep the cursors
// hidden while input goes to local applications.
//
// step is called every tick while grabbed with GetTickCount (now),
// GetLastInputInfo().dwTime (lastInput) and the tick count of the most
// recent hook callback (lastHook), all in the same millisecond clock. It
// trips when input recorded at a previous tick (so the hooks have had at
// least a full tick to see it) is still newer than every hook callback, and
// the hooks have been silent for winHookSilenceMS. Requiring the input to be
// a tick old avoids tripping on the instant between the system recording an
// event and the hook running.
type winWatchdog struct {
	prevInput uint32
	havePrev  bool
}

func (w *winWatchdog) step(now, lastInput, lastHook uint32) bool {
	trip := w.havePrev && int32(w.prevInput-lastHook) > winWatchdogSlack &&
		int32(now-lastHook) >= winHookSilenceMS
	if int32(lastInput-lastHook) > winWatchdogSlack {
		w.prevInput, w.havePrev = lastInput, true
	} else {
		w.havePrev = false
	}
	if trip {
		*w = winWatchdog{}
	}
	return trip
}

// ---- Foreground integrity check ----

// Mandatory integrity level RIDs (winnt.h SECURITY_MANDATORY_*_RID).
const (
	winIntegrityMedium = 0x2000
	winIntegrityHigh   = 0x3000
)

// winSIDLastSubAuthority returns the last sub-authority (the RID) of a SID
// in its binary form: Revision(1) SubAuthorityCount(1) Authority(6)
// SubAuthority[count](4 each, little endian). For an integrity label SID
// (S-1-16-RID) that is the integrity level.
func winSIDLastSubAuthority(sid []byte) (uint32, bool) {
	if len(sid) < 8 || sid[0] != 1 {
		return 0, false
	}
	n := int(sid[1])
	if n == 0 || n > 15 || len(sid) < 8+4*n {
		return 0, false
	}
	o := 8 + 4*(n-1)
	return uint32(sid[o]) | uint32(sid[o+1])<<8 | uint32(sid[o+2])<<16 | uint32(sid[o+3])<<24, true
}

// winForegroundOutranks reports whether UIPI shields the foreground process
// from us: its integrity level is above ours. When its level cannot be read
// (the token of an elevated process typically cannot be opened from a
// medium-integrity process) it is assumed to outrank us unless we ourselves
// run elevated.
func winForegroundOutranks(fg uint32, fgKnown bool, own uint32, ownKnown bool) bool {
	if !ownKnown {
		own = winIntegrityMedium
	}
	if !fgKnown {
		return own < winIntegrityHigh
	}
	return fg > own
}

// ---- Grab window placement ----

// winGrabWindowSize is the side of the (practically invisible: alpha 1/255)
// window put under the pinned cursor while grabbed, so that the window
// receiving the suppressed input is ours rather than whatever (possibly
// elevated) window happens to be at the display center.
const winGrabWindowSize = 64

// winGrabWindowRect returns the grab window's origin and size for park point
// (x,y).
func winGrabWindowRect(x, y int32) (left, top, size int32) {
	return x - winGrabWindowSize/2, y - winGrabWindowSize/2, winGrabWindowSize
}

// ---- Console ----

// Console input mode bits (wincon.h).
const (
	winEnableQuickEditMode = 0x0040
	winEnableExtendedFlags = 0x0080
)

// winQuickEditOff returns the console input mode with QuickEdit disabled.
// While a QuickEdit selection is active, conhost blocks every write to the
// console, which would stall the logging goroutine (and anything waiting on
// it) mid-grab. ENABLE_EXTENDED_FLAGS must be set for SetConsoleMode to
// change the QuickEdit bit at all.
func winQuickEditOff(mode uint32) (uint32, bool) {
	n := (mode &^ winEnableQuickEditMode) | winEnableExtendedFlags
	return n, n != mode
}

// winCtrlComboWindow is how long after we injected a key-down with Ctrl held
// a console CTRL_C_EVENT / CTRL_BREAK_EVENT is attributed to that injection
// (the peer's Cmd+C becomes Ctrl+C here) and ignored instead of shutting
// Crossdesk down.
const winCtrlComboWindow = 500 // ms

// winCtrlComboRecent reports whether an injected Ctrl combination at
// lastNanos (0 = never) explains a console control event at nowNanos.
func winCtrlComboRecent(nowNanos, lastNanos int64) bool {
	if lastNanos == 0 {
		return false
	}
	d := nowNanos - lastNanos
	return d >= 0 && d <= winCtrlComboWindow*1e6
}

// winIsCtrlHID reports whether hid is a Ctrl key.
func winIsCtrlHID(hid uint16) bool { return hid == keymap.LeftCtrl || hid == keymap.RightCtrl }

// ---- Key state queries ----

// Virtual-key codes for the keypad (WinUser.h).
const (
	winVKNumpad0 = 0x60
	winVKDecimal = 0x6E
)

// winKeypadNavVK lists, per keypad HID usage 1..9, 0, '.', the virtual key
// the key produces with NumLock off (with NumLock on it is VK_NUMPADn /
// VK_DECIMAL).
var winKeypadNavVK = [...]uint16{
	0x23, // 1 End
	0x28, // 2 Down
	0x22, // 3 Next (PgDn)
	0x25, // 4 Left
	0x0C, // 5 Clear
	0x27, // 6 Right
	0x24, // 7 Home
	0x26, // 8 Up
	0x21, // 9 Prior (PgUp)
	0x2D, // 0 Insert
	0x2E, // . Delete
}

// winKeypadVKs returns both virtual keys a keypad digit or '.' can produce,
// depending on NumLock (the async key state is kept per virtual key).
func winKeypadVKs(hid uint16) (numLockOn, numLockOff uint16, ok bool) {
	if hid < keymap.Keypad1 || hid > keymap.KeypadPeriod {
		return 0, 0, false
	}
	i := hid - keymap.Keypad1 // 0..8 = digits 1..9, 9 = 0, 10 = '.'
	switch {
	case i <= 8:
		numLockOn = winVKNumpad0 + 1 + i
	case i == 9:
		numLockOn = winVKNumpad0
	default:
		numLockOn = winVKDecimal
	}
	return numLockOn, winKeypadNavVK[i], true
}
