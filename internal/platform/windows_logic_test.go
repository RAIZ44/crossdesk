package platform

// Tests for the OS-independent parts of the Windows backend
// (windows_logic.go). No build tag: they run on any OS.

import (
	"math"
	"testing"
	"unicode/utf16"

	"github.com/RAIZ44/crossdesk/internal/keymap"
)

func TestWinPackUnpack(t *testing.T) {
	for _, c := range [][2]int32{{0, 0}, {1, -1}, {-1920, 1080}, {math.MaxInt32, math.MinInt32}, {-5, -7}} {
		x, y := winUnpack(winPack(c[0], c[1]))
		if x != c[0] || y != c[1] {
			t.Errorf("pack/unpack(%d,%d) = (%d,%d)", c[0], c[1], x, y)
		}
	}
}

func TestWinRoundPoint(t *testing.T) {
	cases := []struct {
		p    Point
		x, y int32
		ok   bool
	}{
		{Point{0, 0}, 0, 0, true},
		{Point{1919.7, 1079.2}, 1919, 1079, true},
		{Point{-0.5, -1920}, -1, -1920, true},
		{Point{math.NaN(), 0}, 0, 0, false},
		{Point{0, math.Inf(1)}, 0, 0, false},
		{Point{1e12, 0}, 0, 0, false},
	}
	for _, c := range cases {
		x, y, ok := winRoundPoint(c.p)
		if ok != c.ok || (ok && (x != c.x || y != c.y)) {
			t.Errorf("winRoundPoint(%v) = %d,%d,%v want %d,%d,%v", c.p, x, y, ok, c.x, c.y, c.ok)
		}
	}
}

func TestWinNormAbs(t *testing.T) {
	cases := []struct{ px, origin, size, want int32 }{
		{0, 0, 1920, 17},
		{1919, 0, 1920, 65518},
		{2500, 0, 1920, 65518}, // clamped to the last pixel
		{-10, 0, 1920, 17},     // clamped to the first pixel
		{-1920, -1920, 3840, 8},
		{1919, -1920, 3840, 65527},
		{0, -1920, 3840, 32776},
		{5, 5, 1, 0}, // degenerate
		{5, 5, 0, 0}, // degenerate
	}
	for _, c := range cases {
		if got := winNormAbs(c.px, c.origin, c.size); got != c.want {
			t.Errorf("winNormAbs(%d,%d,%d) = %d want %d", c.px, c.origin, c.size, got, c.want)
		}
	}
	// Every pixel must map back to itself under both plausible system
	// inverses, and the mapping must be monotonic and within 0..65535.
	for _, size := range []int32{2, 3, 640, 1366, 1920, 2560, 3840, 7680, 15360} {
		prev := int32(-1)
		for px := int32(0); px < size; px++ {
			n := winNormAbs(px, 0, size)
			if n < 0 || n > 65535 || n <= prev {
				t.Fatalf("size %d: bad/non-monotonic value %d at %d", size, n, px)
			}
			prev = n
			if back := int32(int64(n) * int64(size) / 65536); back != px {
				t.Fatalf("size %d: pixel %d -> %d -> %d (floor inverse)", size, px, n, back)
			}
			if back := int32(math.Round(float64(n) * float64(size-1) / 65535)); back != px {
				t.Fatalf("size %d: pixel %d -> %d -> %d (rounding inverse)", size, px, n, back)
			}
		}
	}
}

func TestWinWheelStep(t *testing.T) {
	var acc float64
	total := int32(0)
	for i := 0; i < 1000; i++ {
		total += winWheelStep(&acc, 0.3)
	}
	// 1000 * 0.3 = 300 wheel units: nothing may be lost to truncation
	// (floating-point error may leave up to one unit in the remainder).
	if math.Abs(float64(total)+acc-300) > 1e-6 || math.Abs(acc) >= 1 || total < 299 {
		t.Fatalf("fractional accumulation lost units: total %d acc %v", total, acc)
	}
	acc = 0
	if n := winWheelStep(&acc, -120.5); n != -120 || acc != -0.5 {
		t.Fatalf("got %d acc %v", n, acc)
	}
	if n := winWheelStep(&acc, -0.5); n != -1 || acc != 0 {
		t.Fatalf("got %d acc %v", n, acc)
	}
	if n := winWheelStep(&acc, 240); n != 240 {
		t.Fatalf("got %d", n)
	}
	if n := winWheelStep(&acc, math.NaN()); n != 0 || acc != 0 {
		t.Fatalf("NaN: got %d acc %v", n, acc)
	}
	if n := winWheelStep(&acc, math.Inf(-1)); n != 0 {
		t.Fatalf("Inf: got %d", n)
	}
	if n := winWheelStep(&acc, 1e300); n != winWheelLimit {
		t.Fatalf("huge: got %d", n)
	}
	acc = math.NaN()
	if n := winWheelStep(&acc, 120); n != 120 || acc != 0 {
		t.Fatalf("corrupt acc: got %d acc %v", n, acc)
	}
}

func TestWinHiWordSigned(t *testing.T) {
	if v := winHiWordSigned(uint32(120) << 16); v != 120 {
		t.Errorf("got %d", v)
	}
	if v := winHiWordSigned(uint32(uint16(0xFF88))<<16 | 0x1234); v != -120 {
		t.Errorf("got %d", v)
	}
}

var winTestRects = []winRect{
	{0, 0, 1920, 1080},       // primary
	{-1280, 0, 0, 1024},      // left of primary
	{1920, -200, 4480, 1240}, // right, taller, offset up
}

func TestWinClampAndPark(t *testing.T) {
	cases := []struct{ x, y, cx, cy int32 }{
		{100, 100, 100, 100},
		{1919, 1079, 1919, 1079},
		{1920, 500, 1920, 500}, // inside the right display
		{-1300, 500, -1280, 500},
		{-100, 1050, -100, 1023},
		{5000, -500, 4479, -200},
		{500, 2000, 500, 1079},
	}
	for _, c := range cases {
		x, y := winClamp(c.x, c.y, winTestRects)
		if x != c.cx || y != c.cy {
			t.Errorf("clamp(%d,%d) = %d,%d want %d,%d", c.x, c.y, x, y, c.cx, c.cy)
		}
	}
	if x, y := winClamp(7, 8, nil); x != 7 || y != 8 {
		t.Errorf("no rects: %d,%d", x, y)
	}
	// Park at the right edge of the primary: pinned to the primary's center.
	if x, y := winParkFor(1919, 300, winTestRects); x != 960 || y != 540 {
		t.Errorf("park = %d,%d", x, y)
	}
	if x, y := winParkFor(-1, 300, winTestRects); x != -640 || y != 512 {
		t.Errorf("park left = %d,%d", x, y)
	}
	if x, y := winParkFor(9000, 9000, winTestRects); x != 3200 || y != 520 {
		t.Errorf("park nearest = %d,%d", x, y)
	}
	if x, y := winParkFor(3, 4, nil); x != 3 || y != 4 {
		t.Errorf("park no rects = %d,%d", x, y)
	}
	if x, y := winParkFor(3, 4, []winRect{{0, 0, 0, 0}}); x != 3 || y != 4 {
		t.Errorf("park empty rect = %d,%d", x, y)
	}
}

func TestWinMouseMoveUngrabbed(t *testing.T) {
	ev, ok, nx, ny := winMouseToEvent(winWMMouseMove, 110, 95, 0, false, winGrabView{}, 100, 100, winTestRects)
	if !ok || ev.Type != EvMouseMove || ev.X != 110 || ev.Y != 95 || ev.DX != 10 || ev.DY != -5 || nx != 110 || ny != 95 {
		t.Fatalf("got %+v ok=%v last=%d,%d", ev, ok, nx, ny)
	}
	// pt beyond the right edge of the right display: delta keeps the
	// attempted motion, position is clamped, baseline is the clamped point.
	ev, ok, nx, _ = winMouseToEvent(winWMMouseMove, 4485, 10, 0, false, winGrabView{}, 4479, 10, winTestRects)
	if !ok || ev.DX != 6 || ev.X != 4479 || nx != 4479 {
		t.Fatalf("edge: got %+v ok=%v nx=%d", ev, ok, nx)
	}
	// Zero-delta physical move is still delivered (cursor pinned at edge).
	if _, ok, _, _ = winMouseToEvent(winWMMouseMove, 4479, 10, 0, false, winGrabView{}, 4479, 10, winTestRects); !ok {
		t.Fatal("zero-delta physical move dropped")
	}
	// Zero-delta injected (foreign) move is dropped.
	if _, ok, _, _ = winMouseToEvent(winWMMouseMove, 4479, 10, 0, true, winGrabView{}, 4479, 10, winTestRects); ok {
		t.Fatal("zero-delta injected move delivered")
	}
}

func TestWinMouseMoveGrabbed(t *testing.T) {
	g := winGrabView{on: true, baseX: 960, baseY: 540, repX: 1919, repY: 300}
	ev, ok, nx, ny := winMouseToEvent(winWMMouseMove, 967, 538, 0, false, g, 5, 6, winTestRects)
	if !ok || ev.DX != 7 || ev.DY != -2 || ev.X != 1919 || ev.Y != 300 {
		t.Fatalf("got %+v ok=%v", ev, ok)
	}
	if nx != 5 || ny != 6 {
		t.Fatalf("grabbed move changed baseline: %d,%d", nx, ny)
	}
	if _, ok, _, _ = winMouseToEvent(winWMMouseMove, 960, 540, 0, false, g, 0, 0, winTestRects); ok {
		t.Fatal("move at park point delivered")
	}
	// Buttons while grabbed report the requested park point.
	ev, ok, _, _ = winMouseToEvent(winWMLButtonDown, 960, 540, 0, false, g, 0, 0, winTestRects)
	if !ok || ev.Type != EvButton || ev.Button != BtnLeft || !ev.Down || ev.X != 1919 {
		t.Fatalf("got %+v", ev)
	}
}

func TestWinMouseButtonsAndWheel(t *testing.T) {
	type want struct {
		typ    EventType
		btn    Button
		down   bool
		dx, dy float64
		ok     bool
	}
	cases := []struct {
		msg  uint32
		data uint32
		w    want
	}{
		{winWMLButtonDown, 0, want{EvButton, BtnLeft, true, 0, 0, true}},
		{winWMLButtonUp, 0, want{EvButton, BtnLeft, false, 0, 0, true}},
		{winWMRButtonDown, 0, want{EvButton, BtnRight, true, 0, 0, true}},
		{winWMRButtonUp, 0, want{EvButton, BtnRight, false, 0, 0, true}},
		{winWMMButtonDown, 0, want{EvButton, BtnMiddle, true, 0, 0, true}},
		{winWMMButtonUp, 0, want{EvButton, BtnMiddle, false, 0, 0, true}},
		{winWMXButtonDown, winXButton1 << 16, want{EvButton, BtnBack, true, 0, 0, true}},
		{winWMXButtonUp, winXButton1 << 16, want{EvButton, BtnBack, false, 0, 0, true}},
		{winWMXButtonDown, winXButton2 << 16, want{EvButton, BtnForward, true, 0, 0, true}},
		{winWMXButtonUp, winXButton2 << 16, want{EvButton, BtnForward, false, 0, 0, true}},
		{winWMXButtonDown, 3 << 16, want{ok: false}},
		{winWMMouseWheel, 120 << 16, want{EvScroll, 0, false, 0, 120, true}},
		{winWMMouseWheel, uint32(uint16(0xFF88)) << 16, want{EvScroll, 0, false, 0, -120, true}},
		{winWMMouseWheel, 0, want{ok: false}},
		{winWMMouseHWheel, 30 << 16, want{EvScroll, 0, false, 30, 0, true}},
		{winWMMouseHWheel, uint32(uint16(0xFF88)) << 16, want{EvScroll, 0, false, -120, 0, true}},
		{0x0203, 0, want{ok: false}}, // WM_LBUTTONDBLCLK never reaches LL hooks
	}
	for _, c := range cases {
		ev, ok, _, _ := winMouseToEvent(c.msg, 10, 10, c.data, false, winGrabView{}, 10, 10, winTestRects)
		if ok != c.w.ok {
			t.Errorf("msg %#x data %#x: ok=%v", c.msg, c.data, ok)
			continue
		}
		if !ok {
			continue
		}
		if ev.Type != c.w.typ || ev.Button != c.w.btn || ev.Down != c.w.down || ev.DX != c.w.dx || ev.DY != c.w.dy {
			t.Errorf("msg %#x data %#x: got %+v want %+v", c.msg, c.data, ev, c.w)
		}
	}
}

func TestWinKeyToEvent(t *testing.T) {
	cases := []struct {
		vk, scan, flags uint32
		hid             uint16
		down, ok        bool
	}{
		{0x41, 0x1E, 0, keymap.KeyA, true, true},
		{0x41, 0x1E, winLLKHFUp, keymap.KeyA, false, true},
		{0x26, 0x48, winLLKHFExtended, keymap.KeyUp, true, true},       // arrow (E0 48)
		{0x68, 0x48, 0, keymap.Keypad8, true, true},                    // keypad 8
		{0x0D, 0x1C, winLLKHFExtended, keymap.KeypadEnter, true, true}, // keypad Enter
		{0xA3, 0x1D, winLLKHFExtended | winLLKHFUp, keymap.RightCtrl, false, true},
		{0x5B, 0x5B, winLLKHFExtended, keymap.LeftGUI, true, true},
		{0x13, 0x45, 0, keymap.KeyPause, true, true},                  // VK_PAUSE
		{0x90, 0x45, winLLKHFExtended, keymap.KeyNumLock, true, true}, // VK_NUMLOCK
		{0x2C, 0x37, winLLKHFExtended, keymap.KeyPrintScreen, true, true},
		{0xA0, 0x2A, winLLKHFExtended, 0, false, false},        // fake shift E0 2A
		{0xA2, 0x21D, 0, 0, false, false},                      // AltGr's fake LCtrl
		{winVKPacket, 0x41, winLLKHFInjected, 0, false, false}, // VK_PACKET
		{0x41, 0x10000, 0, 0, false, false},
		{0x41, 0, 0, 0, false, false},
	}
	for _, c := range cases {
		ev, ok := winKeyToEvent(c.vk, c.scan, c.flags)
		if ok != c.ok {
			t.Errorf("vk %#x scan %#x flags %#x: ok=%v", c.vk, c.scan, c.flags, ok)
			continue
		}
		if ok && (ev.Type != EvKey || ev.HID != c.hid || ev.Down != c.down) {
			t.Errorf("vk %#x scan %#x flags %#x: got %+v", c.vk, c.scan, c.flags, ev)
		}
	}
}

func TestWinKeyInputFor(t *testing.T) {
	cases := []struct {
		hid   uint16
		down  bool
		vk    uint16
		scan  uint16
		flags uint32
	}{
		{keymap.KeyA, true, 0, 0x1E, winKeyEventFScanCode},
		{keymap.KeyA, false, 0, 0x1E, winKeyEventFScanCode | winKeyEventFKeyUp},
		{keymap.KeyLeft, true, 0, 0x4B, winKeyEventFScanCode | winKeyEventFExtendedKey},
		{keymap.RightAlt, false, 0, 0x38, winKeyEventFScanCode | winKeyEventFExtendedKey | winKeyEventFKeyUp},
		{keymap.KeypadEnter, true, 0, 0x1C, winKeyEventFScanCode | winKeyEventFExtendedKey},
		{keymap.KeyPause, true, 0x13, 0x45, 0},
		{keymap.KeyPause, false, 0x13, 0x45, winKeyEventFKeyUp},
		{keymap.KeyNumLock, true, 0x90, 0x45, winKeyEventFExtendedKey},
		{keymap.KeyPrintScreen, true, 0x2C, 0x37, winKeyEventFExtendedKey},
	}
	for _, c := range cases {
		vk, scan, flags, ok := winKeyInputFor(c.hid, c.down)
		if !ok || vk != c.vk || scan != c.scan || flags != c.flags {
			t.Errorf("hid %#x down=%v: got vk %#x scan %#x flags %#x ok=%v, want vk %#x scan %#x flags %#x",
				c.hid, c.down, vk, scan, flags, ok, c.vk, c.scan, c.flags)
		}
	}
	if _, _, _, ok := winKeyInputFor(0, true); ok {
		t.Error("HID 0 accepted")
	}
	if _, _, _, ok := winKeyInputFor(0xFFFF, true); ok {
		t.Error("HID 0xFFFF accepted")
	}
	// Round trip: every key the hook can report must be injectable.
	for scan := uint32(1); scan < 0x100; scan++ {
		for _, f := range []uint32{0, winLLKHFExtended} {
			ev, ok := winKeyToEvent(0, scan, f)
			if !ok {
				continue
			}
			if _, _, _, ok := winKeyInputFor(ev.HID, true); !ok {
				t.Errorf("scan %#x flags %#x -> HID %#x not injectable", scan, f, ev.HID)
			}
		}
	}
}

func TestWinButtonInput(t *testing.T) {
	cases := []struct {
		b     Button
		down  bool
		flags uint32
		data  uint32
	}{
		{BtnLeft, true, winMouseEventFLeftDown, 0},
		{BtnLeft, false, winMouseEventFLeftUp, 0},
		{BtnRight, true, winMouseEventFRightDown, 0},
		{BtnMiddle, false, winMouseEventFMiddleUp, 0},
		{BtnBack, true, winMouseEventFXDown, winXButton1},
		{BtnForward, false, winMouseEventFXUp, winXButton2},
	}
	for _, c := range cases {
		f, d, ok := winButtonInput(c.b, c.down)
		if !ok || f != c.flags || d != c.data {
			t.Errorf("button %d down=%v: got %#x %#x %v", c.b, c.down, f, d, ok)
		}
	}
	for _, b := range []Button{0, 6, 255} {
		if _, _, ok := winButtonInput(b, true); ok {
			t.Errorf("button %d accepted", b)
		}
	}
}

func TestWinClipboardEncoding(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"abc", "abc"},
		{"a\nb", "a\r\nb"},
		{"a\r\nb", "a\r\nb"},
		{"\n\n", "\r\n\r\n"},
		{"a\rb", "a\rb"},
		{"x\x00y", "xy"},
		{"héllo 世界 😀", "héllo 世界 😀"},
		{"bad\xffutf8", "bad�utf8"},
	}
	for _, c := range cases {
		u := winEncodeClipboard(c.in)
		if len(u) == 0 || u[len(u)-1] != 0 {
			t.Fatalf("%q: not NUL-terminated", c.in)
		}
		if got := string(utf16.Decode(u[:len(u)-1])); got != c.want {
			t.Errorf("encode %q = %q want %q", c.in, got, c.want)
		}
		if got := winDecodeUTF16(u); got != c.want {
			t.Errorf("decode(encode %q) = %q want %q", c.in, got, c.want)
		}
	}
	if got := winDecodeUTF16([]uint16{'h', 'i', 0, 'x'}); got != "hi" {
		t.Errorf("decode stops at NUL: %q", got)
	}
	if got := winDecodeUTF16([]uint16{'a', 0xD800, 'b'}); got != "a�b" {
		t.Errorf("unpaired surrogate: %q", got)
	}
	if got := winDecodeUTF16([]uint16{'n', 'o', 'n', 'u', 'l'}); got != "nonul" {
		t.Errorf("unterminated: %q", got)
	}
}

func TestWinUIPIHintPresent(t *testing.T) {
	if len(WindowsUIPIHint) < 40 {
		t.Fatal("hint missing")
	}
}
