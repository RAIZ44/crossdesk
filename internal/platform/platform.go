// Package platform abstracts OS-level input capture and injection.
//
// Coordinates are "native units" in a single global, y-down space:
//   - macOS: global display points (CGDisplayBounds space, origin = top-left of main display)
//   - Windows: virtual-desktop physical pixels (process is Per-Monitor-V2 DPI aware)
//
// Each OS has exactly one implementation (darwin.go / windows.go) selected by
// build tags; other OSes get a stub that returns ErrUnsupported.
package platform

import (
	"errors"

	"github.com/RAIZ44/crossdesk/internal/proto"
)

var ErrUnsupported = errors.New("platform: unsupported OS")

type Point struct{ X, Y float64 }

// Rect is a display rectangle in native units. Max is exclusive: a display at
// X=0 with width 1920 has MinX=0, MaxX=1920 and its last pixel column is 1919.
type Rect struct{ MinX, MinY, MaxX, MaxY float64 }

func (r Rect) Contains(p Point) bool {
	return p.X >= r.MinX && p.X < r.MaxX && p.Y >= r.MinY && p.Y < r.MaxY
}
func (r Rect) W() float64 { return r.MaxX - r.MinX }
func (r Rect) H() float64 { return r.MaxY - r.MinY }

// ClipData is a clipboard snapshot (defined in proto so packages that only
// move clipboards around don't depend on the OS layer).
type ClipData = proto.ClipData

// Main runs f while the platform owns the process main thread, and returns
// f's error. macOS needs the main thread for AppKit (drag sessions); there
// Main runs the AppKit event loop on the main thread and f on another
// goroutine. Elsewhere it just calls f. cmd/crossdesk's main() must call it
// directly from main().
//
// Implemented per OS: darwin_main.go, windows_main.go, stub.go.

type EventType uint8

const (
	EvMouseMove EventType = iota + 1
	EvButton
	EvScroll
	EvKey
)

type Button uint8

const (
	BtnLeft Button = iota + 1
	BtnRight
	BtnMiddle
	BtnBack    // "X1" on Windows, button 3 on macOS
	BtnForward // "X2" on Windows, button 4 on macOS
)

// Event is a PHYSICAL (not injected by us) input event observed by capture.
//
// EvMouseMove: X,Y = absolute cursor position after the move (when grabbed,
//
//	the park position). DX,DY = relative motion in native units. When the
//	cursor is pinned against a screen edge, DX/DY still report the attempted
//	motion where the OS makes it available (macOS does; on Windows the
//	implementation derives it and it may be 0 at the edge).
//
// EvButton: Button, Down.
// EvScroll: DX,DY in wheel units where 120 == one notch (Windows WHEEL_DELTA
//
//	convention). DY > 0 means wheel rotated away from the user (scroll up),
//	DX > 0 means scroll right. Values may be fractional (trackpads).
//	The value is what local apps would see (i.e. after macOS "natural
//	scrolling" is applied), so forwarding it as-is preserves feel.
//
// EvKey: HID = USB HID usage ID (Keyboard/Keypad page 0x07), Down.
//
//	Modifiers are reported as individual key down/up events
//	(0xE0..0xE7), never as flags. Repeat is true for OS auto-repeat
//	key-downs of a key that is being held (they ARE delivered: injected
//	key-downs are not auto-repeated by either OS, so the receiver needs them).
//	Repeat must be accurate: a fresh physical press is Repeat=false even if
//	the platform missed the previous key-up (e.g. Win+L, Ctrl+Alt+Del).
type Event struct {
	Type   EventType
	X, Y   float64
	DX, DY float64
	Button Button
	Down   bool
	Repeat bool
	HID    uint16
}

// Handler receives captured events. It is called on the platform's capture
// thread and MUST return quickly (never block): Windows silently removes
// low-level hooks that take more than ~300ms, and macOS disables slow taps.
type Handler func(Event)

type Platform interface {
	// OS returns "darwin" or "windows".
	OS() string

	// Displays returns every active display rectangle in native units.
	Displays() ([]Rect, error)

	// CursorPos returns the current cursor position in native units.
	CursorPos() (Point, error)

	// Start installs the global capture hook and begins delivering physical
	// events to h. It returns once the hook is live (or with an error, e.g.
	// missing macOS Accessibility / Input Monitoring permission). Events we
	// injected ourselves are never delivered to h.
	Start(h Handler) error

	// SetGrab(true, park): from now on suppress ALL physical mouse/keyboard
	// input locally (it still goes to the handler), pin the cursor at park,
	// keep reporting relative motion, and hide the cursor (best effort).
	// SetGrab(false, _): stop suppressing, unpin, show the cursor again.
	// Must be safe to call from any goroutine and idempotent.
	SetGrab(on bool, park Point) error

	// WarpCursor moves the cursor instantly without generating an input event
	// that apps would treat as user motion (used for parking / entry).
	WarpCursor(p Point) error

	// MoveCursor injects an absolute mouse move to p (apps see real motion;
	// if an injected button is held, macOS gets a *Dragged event).
	MoveCursor(p Point) error

	// IsKeyDown reports whether the OS currently believes the physical key
	// is held (macOS: CGEventSourceKeyState(HIDSystemState); Windows:
	// GetAsyncKeyState). Used to drop stale tracked state, e.g. key-ups the
	// hooks never saw. Only meaningful while NOT grabbed (suppressed keys may
	// not update OS state). Unknown/unmappable keys report false.
	IsKeyDown(hid uint16) bool

	// InjectButton / InjectScroll / InjectKey synthesize input. Scroll units
	// and HID codes follow the Event conventions above. InjectKey(hid, true)
	// for a key already injected down is an auto-repeat (macOS marks it with
	// kCGKeyboardEventAutorepeat).
	InjectButton(b Button, down bool) error
	InjectScroll(dx, dy float64) error
	InjectKey(hid uint16, down bool) error

	// Clipboard text (UTF-8).
	ClipboardText() (string, error)
	SetClipboardText(s string) error

	// ---- Rich clipboard (see docs/FILE_SHARING.md) ----

	// ClipboardSeq returns a number that changes whenever the clipboard
	// content changes (macOS NSPasteboard changeCount, Windows
	// GetClipboardSequenceNumber). Cheap; callable from any goroutine.
	ClipboardSeq() uint64
	// ReadClipboard snapshots every supported representation currently on
	// the clipboard. Formats that are absent are left empty. Files are
	// absolute local paths (files and/or folders). May block briefly.
	ReadClipboard() (ClipData, error)
	// WriteClipboard replaces the clipboard with all non-empty
	// representations in c, as ONE clipboard item so apps pick their
	// preferred format (e.g. Text+HTML+RTF from a web page; PNG+TIFF/DIB
	// for images; file URLs / CF_HDROP for Files — Files paths must exist).
	WriteClipboard(c ClipData) error

	// ---- Drag and drop across machines (see docs/FILE_SHARING.md) ----

	// DraggedFiles reports the files of an OS drag-and-drop that is in
	// progress on this machine right now (the physical left button is held
	// and an app such as Finder/Explorer is dragging files). ok=false when
	// no file drag is in progress or it cannot be determined yet. Must be
	// cheap and non-blocking: core polls it while the cursor sits on the
	// peer edge with the left button held.
	DraggedFiles() (paths []string, ok bool)
	// CancelLocalDrag aborts the local OS drag after it moved to the peer,
	// so the source app doesn't drop it locally (e.g. injects Escape
	// locally while grabbed). Best effort.
	CancelLocalDrag() error
	// BeginDrag starts an OS drag session on THIS machine carrying the
	// given existing local paths, anchored at the current cursor position.
	// The platform injects the left-button down itself; afterwards core's
	// MoveCursor calls move the drag, and core's InjectButton(BtnLeft,false)
	// performs the drop at the cursor. Returns once the session is live
	// (or an error). Only one session at a time.
	BeginDrag(paths []string) error
	// CancelDrag aborts a session started by BeginDrag (Escape + release),
	// leaving no button held. No-op when none is active.
	CancelDrag() error

	// Close removes hooks and restores the cursor / any global state.
	// Must be safe to call more than once.
	Close() error
}
