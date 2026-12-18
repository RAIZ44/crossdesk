//go:build darwin

// C boundary for the macOS platform implementation. Everything here is plain
// C (no Objective-C types) so the cgo preamble in darwin.go can include it.
// The implementation lives in darwin_bridge.m.

#ifndef CROSSDESK_DARWIN_BRIDGE_H
#define CROSSDESK_DARWIN_BRIDGE_H

#include <stddef.h>
#include <stdint.h>

// Value stored in kCGEventSourceUserData of every event we synthesize. The
// event tap passes events carrying it straight through without reporting
// them, so our own injections are never fed back to the handler.
#define MS_EVENT_MAGIC ((int64_t)0x4D534852424B564DLL) // "MSHRBKVM"

// msEvent.kind values.
enum {
	MS_EV_NONE = 0,
	MS_EV_MOVE = 1,   // moved / any dragged
	MS_EV_BUTTON = 2, // any mouse down/up
	MS_EV_SCROLL = 3, // scroll wheel / trackpad scroll
	MS_EV_KEY = 4,    // keyDown / keyUp
	MS_EV_FLAGS = 5,  // flagsChanged (modifier keys)
	MS_EV_SYSDEF = 6  // NSEventTypeSystemDefined (media / volume / brightness keys)
};

// NSEventTypeSystemDefined event type and the subtypes we look at.
#define MS_NX_SYSDEFINED 14
#define MS_NX_SUBTYPE_AUX_MOUSE_BUTTONS 7
#define MS_NX_SUBTYPE_AUX_CONTROL_BUTTONS 8

// msEvent is the POD the tap callback hands to Go. It is filled on the C
// stack and only valid for the duration of the msGoTapEvent call.
typedef struct {
	int32_t kind;
	int32_t button;     // kCGMouseEventButtonNumber (0 left, 1 right, 2 middle, 3 back, 4 forward)
	int32_t down;       // button / key pressed
	int32_t keycode;    // kCGKeyboardEventKeycode
	int32_t autorepeat; // kCGKeyboardEventAutorepeat
	int32_t continuous; // kCGScrollWheelEventIsContinuous
	int32_t grabbed;    // the grab flag as read at the start of the callback
	int32_t caps_restore; // flagsChanged for Caps Lock while grabbed: the lock
	                      // state the tap restores right after (0/1), else -1
	int32_t subtype;    // MS_EV_SYSDEF: NSEvent subtype
	int64_t data1;      // MS_EV_SYSDEF: NSEvent data1
	uint64_t flags;     // CGEventGetFlags
	double x, y;        // location (the park point while grabbed)
	double dx, dy;      // kCGMouseEventDeltaX / Y
	double line1, line2;   // kCGScrollWheelEventDeltaAxis1 / 2 (lines)
	double point1, point2; // kCGScrollWheelEventPointDeltaAxis1 / 2 (pixels)
	double frac1, frac2; // kCGScrollWheelEventFixedPtDeltaAxis1 / 2 (fractional lines)
} msEvent;

// Permissions. Each returns 1 when granted. With prompt/request != 0 the
// system may show its permission dialog (non-blocking).
int ms_ax_trusted(int prompt);
int ms_listen_access(int request);
int ms_post_access(int request);
int ms_tap_probe(void);

// Event tap lifecycle. ms_tap_create and ms_tap_run must be called on the
// same OS thread; ms_tap_run blocks in a CFRunLoop until ms_tap_stop (which
// is safe from any thread) and tears the tap down before returning.
// ms_tap_create returns 0 on success, < 0 on failure.
int ms_tap_create(void);
void ms_tap_run(void);
void ms_tap_stop(void);
// Number of times the system disabled the tap and we re-enabled it.
uint64_t ms_tap_reenables(void);

// Grab: suppression flag read by the tap callback, cursor association,
// parking and hiding. Callers serialize these (Go holds a mutex).
// ms_set_grab(0, ...) always ends with the mouse associated and the cursor
// shown (once, balanced), even when not grabbed.
void ms_set_grab(int on, double x, double y);
void ms_set_park(double x, double y);
void ms_warp(double x, double y);

// Queries.
int ms_displays(double *out, int max); // writes 4 doubles per display; returns count or -1
int ms_cursor_pos(double *x, double *y); // 0 ok, -1 failure
uint64_t ms_current_flags(void);
double ms_double_click_interval(void);
// Initializes AppKit-dependent input values on the main thread.
void ms_input_appkit_prepare(void);
// 1 when the HID system believes the key with this virtual keycode is held.
int ms_key_state(int keycode);
// Secure Event Input: ms_secure_input returns 1 while some process has it
// enabled; ms_secure_input_pid returns that process's pid (0 if unknown) and
// writes its name (NUL-terminated, possibly empty) to name.
int ms_secure_input(void);
int ms_secure_input_pid(char *name, int name_len);

// Injection. src is the handle from ms_source_create. All return 0 on
// success, -1 if the event could not be created.
void *ms_source_create(void);
void ms_source_release(void *src);
int ms_post_mouse(void *src, int type, int button, double x, double y, int64_t click_state, uint64_t flags);
// autorepeat marks a key-down as an OS auto-repeat (kCGKeyboardEventAutorepeat).
int ms_post_key(void *src, int keycode, int down, int flags_changed, int autorepeat, uint64_t flags);
// ms_post_media posts an NSEventTypeSystemDefined aux-control-button event
// (subtype 8) for an NX_KEYTYPE_* key, as a real media / volume key does.
int ms_post_media(int nx_key, int down, int repeat);
// unit is MS_SCROLL_PIXEL or MS_SCROLL_LINE (kCGScrollEventUnit*).
// vertical: + = up; horizontal: + = left (macOS axis 2).
int ms_post_scroll(void *src, int unit, int32_t vertical, int32_t horizontal, uint64_t flags);
#define MS_SCROLL_PIXEL 0
#define MS_SCROLL_LINE 1

// Clipboard (NSPasteboard general pasteboard, plain text). ms_clipboard_get
// returns a malloc'd UTF-8 buffer (free with free()) and its length, or NULL
// with *len = 0 when the pasteboard holds no text.
char *ms_clipboard_get(size_t *len);
int ms_clipboard_set(const char *s, size_t len);

#endif
