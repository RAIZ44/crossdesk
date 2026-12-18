package platform

// Errors returned by the Windows implementation. This file has no build tag
// (the "windows_" prefix is not a GOOS suffix) so that OS-independent code,
// e.g. the core or the CLI, can match them with errors.Is on every OS.

import "errors"

// ErrElevatedForeground is returned by SetGrab(true) on Windows when the
// foreground window belongs to a process running at a higher integrity
// level (an elevated / "Run as administrator" program) and Crossdesk could
// not take the foreground from it. User Interface Privilege Isolation hides
// that window's input from Crossdesk's hooks, so a grab could neither
// suppress nor forward keystrokes (they would be typed into the elevated
// window, behind a hidden cursor). Nothing was grabbed or hidden; the caller
// should stay local. See WindowsUIPIHint.
var ErrElevatedForeground = errors.New("platform: an elevated (administrator) window has the " +
	"keyboard focus and Crossdesk cannot take it; input stays local (run Crossdesk as " +
	"administrator, or focus another window first)")

// ErrInputHookLost is returned by the next SetGrab call after the Windows
// hook watchdog found that physical input was arriving but the low-level
// hooks had stopped seeing it (Windows removed a hook after a timeout, or an
// elevated window took the focus) while grabbed. The platform has already
// ungrabbed, restored the cursor and reinstalled its hooks; the error only
// reports that the previous grab ended on its own.
var ErrInputHookLost = errors.New("platform: input hooks stopped receiving input while grabbed; " +
	"released the grab and reinstalled the hooks")

// GrabLossReporter is optionally implemented by a Platform whose grab can
// end on its own (the Windows hook watchdog, see ErrInputHookLost). GrabLost
// reports, without clearing it, that the grab has been released by the
// platform since the last SetGrab call; the next SetGrab then returns
// ErrInputHookLost. A caller that is forwarding input should poll it while
// grabbed and leave its controlling state, because local input is no longer
// suppressed. Use a type assertion: other platforms do not implement it.
type GrabLossReporter interface {
	GrabLost() bool
}
