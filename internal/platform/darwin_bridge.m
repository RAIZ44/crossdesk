//go:build darwin

// macOS input capture / injection primitives for package platform.
//
// Design: the CGEventTap callback runs on a dedicated thread (a locked Go
// goroutine running a CFRunLoop). It copies the few fields we need into an
// msEvent POD and calls the exported Go function msGoTapEvent, then decides
// whether to suppress the event from a C atomic flag, so the suppression
// decision never depends on Go scheduling. Everything else here is a thin
// wrapper over CoreGraphics / AppKit; policy lives in Go.
//
// Compiled without ARC: Objective-C objects are only used inside
// @autoreleasepool blocks and never retained beyond them.

#import <AppKit/AppKit.h>
#include <ApplicationServices/ApplicationServices.h>
#include <CoreFoundation/CoreFoundation.h>
#include <CoreGraphics/CoreGraphics.h>
#include <IOKit/IOKitLib.h>
#include <IOKit/hidsystem/IOHIDLib.h>
#include <IOKit/hidsystem/IOHIDParameter.h>
#include <IOKit/hidsystem/IOHIDShared.h>
#include <dlfcn.h>
#include <dispatch/dispatch.h>
#include <libproc.h>
#include <math.h>
#include <pthread.h>
#include <stdatomic.h>
#include <stdlib.h>
#include <string.h>

#include "darwin_bridge.h"
#include "darwin_share.h"
#include "_cgo_export.h"

// Carbon (HIToolbox). Declared here instead of including the huge Carbon
// umbrella header; darwin.go links -framework Carbon.
extern Boolean IsSecureEventInputEnabled(void);

// ---------------------------------------------------------------------------
// Shared state

// Grab state, read lock-free by the tap callback.
static atomic_int g_grabbed;
static _Atomic double g_park_x;
static _Atomic double g_park_y;

// Cursor hide balance: CGDisplayHideCursor/ShowCursor keep a per-connection
// counter, so we only ever hide once and show once to keep it balanced.
static int g_hidden; // guarded by the Go-side mutex

// Caps Lock state observed when the grab started (0/1), or -1 when unknown
// (not grabbed, or IOKit unavailable). While grabbed, a physical Caps Lock
// press has already toggled the system lock state (and LED) before the tap
// sees it; the tap restores this value so the Mac's state is untouched.
static atomic_int g_caps_saved = -1;

static _Atomic double click_interval = 0.5;
static atomic_int input_appkit_ready;
// Immutable CoreGraphics copies survive until process exit. Injection must
// never synchronously dispatch to AppKit while Go holds its input mutex.
static CGEventRef media_templates[3][2][2];

void ms_input_appkit_prepare(void) {
	if (!pthread_main_np() || atomic_load(&input_appkit_ready)) return;
	atomic_store(&click_interval, [NSEvent doubleClickInterval]);
	const int keys[] = {0, 1, 7};
	for (int k = 0; k < 3; k++) for (int down = 0; down < 2; down++) for (int repeat = 0; repeat < 2; repeat++) {
		int state = down ? 0xA : 0xB;
		// The layout real hardware uses: data1 = key << 16 | state << 8 |
		// repeat; modifierFlags carries the state byte as well.
		NSInteger data1 = ((NSInteger)keys[k] << 16) | ((NSInteger)state << 8) | repeat;
		NSEvent *ns = [NSEvent otherEventWithType:NSEventTypeSystemDefined
		                                location:NSZeroPoint modifierFlags:(NSEventModifierFlags)(state << 8)
		                               timestamp:0 windowNumber:0 context:nil
		                                 subtype:MS_NX_SUBTYPE_AUX_CONTROL_BUTTONS data1:data1 data2:-1];
		CGEventRef cg = ns ? ns.CGEvent : NULL;
		if (cg) media_templates[k][down][repeat] = CGEventCreateCopy(cg);
	}
	atomic_store(&input_appkit_ready, 1);
}

typedef struct {
	atomic_int refs;
	dispatch_semaphore_t ready;
	CGEventRef event;
	int32_t subtype;
	int64_t data1;
} MSMediaFields;

static void media_fields_release(MSMediaFields *r) {
	if (atomic_fetch_sub(&r->refs, 1) == 1) {
		CFRelease(r->event);
		dispatch_release(r->ready);
		free(r);
	}
}

static int media_fields(CGEventRef event, msEvent *e) {
	if (!ms_app_active()) return 0;
	MSMediaFields *r = calloc(1, sizeof *r);
	if (!r) return 0;
	r->event = CGEventCreateCopy(event);
	r->ready = dispatch_semaphore_create(0);
	if (!r->event || !r->ready) {
		if (r->event) CFRelease(r->event);
		if (r->ready) dispatch_release(r->ready);
		free(r);
		return 0;
	}
	atomic_init(&r->refs, 2);
	dispatch_async(dispatch_get_main_queue(), ^{ @autoreleasepool {
		@try {
			NSEvent *ns = [NSEvent eventWithCGEvent:r->event];
			r->subtype = (int32_t)ns.subtype;
			r->data1 = (int64_t)ns.data1;
		} @catch (NSException *exception) { (void)exception; }
		dispatch_semaphore_signal(r->ready);
		media_fields_release(r);
	} });
	// Never let a pasteboard provider or AppKit tracking loop stall the tap.
	int ok = dispatch_semaphore_wait(r->ready, dispatch_time(DISPATCH_TIME_NOW, 5 * NSEC_PER_MSEC)) == 0;
	if (ok) { e->subtype = r->subtype; e->data1 = r->data1; }
	media_fields_release(r);
	return ok;
}

// Tap objects. g_tap / g_tap_src are only touched on the tap thread (and the
// callback, which also runs there); g_runloop is shared with ms_tap_stop and
// protected by g_rl_lock.
static CFMachPortRef g_tap;
static CFRunLoopSourceRef g_tap_src;
static CFRunLoopRef g_runloop;
static pthread_mutex_t g_rl_lock = PTHREAD_MUTEX_INITIALIZER;
static atomic_int g_stop;
static atomic_uint_fast64_t g_reenables;

// ---------------------------------------------------------------------------
// Permissions

int ms_ax_trusted(int prompt) {
	if (!prompt) {
		return AXIsProcessTrusted() ? 1 : 0;
	}
	const void *keys[] = {kAXTrustedCheckOptionPrompt};
	const void *vals[] = {kCFBooleanTrue};
	CFDictionaryRef opts = CFDictionaryCreate(kCFAllocatorDefault, keys, vals, 1,
	                                          &kCFTypeDictionaryKeyCallBacks,
	                                          &kCFTypeDictionaryValueCallBacks);
	if (!opts) {
		return AXIsProcessTrusted() ? 1 : 0;
	}
	Boolean ok = AXIsProcessTrustedWithOptions(opts);
	CFRelease(opts);
	return ok ? 1 : 0;
}

int ms_listen_access(int request) {
	if (CGPreflightListenEventAccess()) {
		return 1;
	}
	if (request) {
		// Shows the Input Monitoring prompt (once per app) and adds the app
		// to the list in System Settings; it does not grant anything.
		CGRequestListenEventAccess();
	}
	return 0;
}

int ms_post_access(int request) {
	if (CGPreflightPostEventAccess()) {
		return 1;
	}
	if (request) {
		CGRequestPostEventAccess();
	}
	return 0;
}

// ---------------------------------------------------------------------------
// Event tap

static int is_mouse_type(CGEventType t) {
	switch (t) {
	case kCGEventMouseMoved:
	case kCGEventLeftMouseDragged:
	case kCGEventRightMouseDragged:
	case kCGEventOtherMouseDragged:
	case kCGEventLeftMouseDown:
	case kCGEventLeftMouseUp:
	case kCGEventRightMouseDown:
	case kCGEventRightMouseUp:
	case kCGEventOtherMouseDown:
	case kCGEventOtherMouseUp:
	case kCGEventScrollWheel:
		return 1;
	default:
		return 0;
	}
}

// ---------------------------------------------------------------------------
// IOHIDSystem connection (Caps Lock state). Opened once, lazily, best effort.

static io_connect_t g_hid_conn; // MACH_PORT_NULL when unavailable
static pthread_once_t g_hid_once = PTHREAD_ONCE_INIT;

static void hid_open(void) {
	io_service_t svc = IOServiceGetMatchingService(MACH_PORT_NULL, IOServiceMatching(kIOHIDSystemClass));
	if (!svc) {
		return;
	}
	io_connect_t conn = MACH_PORT_NULL;
	if (IOServiceOpen(svc, mach_task_self(), kIOHIDParamConnectType, &conn) == KERN_SUCCESS) {
		g_hid_conn = conn;
	}
	IOObjectRelease(svc);
}

static io_connect_t hid_conn(void) {
	pthread_once(&g_hid_once, hid_open);
	return g_hid_conn;
}

#pragma clang diagnostic push
#pragma clang diagnostic ignored "-Wdeprecated-declarations"
// Returns the Caps Lock lock state (0/1), or -1 if it cannot be read.
static int caps_lock_get(void) {
	io_connect_t c = hid_conn();
	if (c == MACH_PORT_NULL) {
		return -1;
	}
	bool on = false;
	if (IOHIDGetModifierLockState(c, kIOHIDCapsLockState, &on) != KERN_SUCCESS) {
		return -1;
	}
	return on ? 1 : 0;
}

static void caps_lock_set(int on) {
	io_connect_t c = hid_conn();
	if (c == MACH_PORT_NULL || on < 0) {
		return;
	}
	(void)IOHIDSetModifierLockState(c, kIOHIDCapsLockState, on ? true : false);
}
#pragma clang diagnostic pop

#define MS_KVK_CAPSLOCK 0x39

static CGEventRef ms_tap_cb(CGEventTapProxy proxy, CGEventType type, CGEventRef event, void *refcon) {
	(void)proxy;
	(void)refcon;

	// The system disables a tap whose callback is too slow, or when secure
	// input / the user toggles it. Turn it straight back on; the event passed
	// here is not a real input event.
	if (type == kCGEventTapDisabledByTimeout || type == kCGEventTapDisabledByUserInput) {
		if (g_tap) {
			CGEventTapEnable(g_tap, true);
		}
		atomic_fetch_add(&g_reenables, 1);
		return event;
	}
	if (!event) {
		return event;
	}

	// Our own injections: deliver untouched, never report.
	if (CGEventGetIntegerValueField(event, kCGEventSourceUserData) == MS_EVENT_MAGIC) {
		return event;
	}

	msEvent e;
	memset(&e, 0, sizeof e);
	e.caps_restore = -1;
	e.flags = (uint64_t)CGEventGetFlags(event);
	CGPoint loc = CGEventGetLocation(event);
	e.x = loc.x;
	e.y = loc.y;

	int grabbed = atomic_load(&g_grabbed);
	e.grabbed = grabbed;
	if (grabbed && is_mouse_type(type)) {
		double px = atomic_load_explicit(&g_park_x, memory_order_relaxed);
		double py = atomic_load_explicit(&g_park_y, memory_order_relaxed);
		// With the mouse disassociated the cursor should not move, but some
		// system transitions (screen lock, display reconfiguration, another
		// app re-associating) can let it escape. Pin it back; warping
		// generates no event, so this cannot recurse.
		if (fabs(loc.x - px) > 1.0 || fabs(loc.y - py) > 1.0) {
			CGWarpMouseCursorPosition(CGPointMake(px, py));
			CGAssociateMouseAndMouseCursorPosition(false);
			// An ungrab may have run between our load of g_grabbed and the
			// disassociate above (ms_set_grab clears the flag BEFORE it
			// re-associates). If so, undo the disassociation, or the local
			// mouse would stay frozen with nothing left to re-associate it.
			if (!atomic_load(&g_grabbed)) {
				CGAssociateMouseAndMouseCursorPosition(true);
			}
		}
		e.x = px;
		e.y = py;
	}

	// 1 = this event type/subtype is suppressed while grabbed.
	int suppressible = 1;

	switch (type) {
	case kCGEventMouseMoved:
	case kCGEventLeftMouseDragged:
	case kCGEventRightMouseDragged:
	case kCGEventOtherMouseDragged:
		e.kind = MS_EV_MOVE;
		e.dx = CGEventGetDoubleValueField(event, kCGMouseEventDeltaX);
		e.dy = CGEventGetDoubleValueField(event, kCGMouseEventDeltaY);
		break;
	case kCGEventLeftMouseDown:
	case kCGEventRightMouseDown:
	case kCGEventOtherMouseDown:
		e.kind = MS_EV_BUTTON;
		e.down = 1;
		e.button = (int32_t)CGEventGetIntegerValueField(event, kCGMouseEventButtonNumber);
		break;
	case kCGEventLeftMouseUp:
	case kCGEventRightMouseUp:
	case kCGEventOtherMouseUp:
		e.kind = MS_EV_BUTTON;
		e.button = (int32_t)CGEventGetIntegerValueField(event, kCGMouseEventButtonNumber);
		break;
	case kCGEventScrollWheel:
		e.kind = MS_EV_SCROLL;
		e.continuous = (int32_t)CGEventGetIntegerValueField(event, kCGScrollWheelEventIsContinuous);
		e.line1 = (double)CGEventGetIntegerValueField(event, kCGScrollWheelEventDeltaAxis1);
		e.line2 = (double)CGEventGetIntegerValueField(event, kCGScrollWheelEventDeltaAxis2);
		e.point1 = CGEventGetDoubleValueField(event, kCGScrollWheelEventPointDeltaAxis1);
		e.point2 = CGEventGetDoubleValueField(event, kCGScrollWheelEventPointDeltaAxis2);
		e.frac1 = CGEventGetDoubleValueField(event, kCGScrollWheelEventFixedPtDeltaAxis1);
		e.frac2 = CGEventGetDoubleValueField(event, kCGScrollWheelEventFixedPtDeltaAxis2);
		break;
	case kCGEventKeyDown:
	case kCGEventKeyUp:
		e.kind = MS_EV_KEY;
		e.down = (type == kCGEventKeyDown);
		e.keycode = (int32_t)CGEventGetIntegerValueField(event, kCGKeyboardEventKeycode);
		e.autorepeat = (int32_t)CGEventGetIntegerValueField(event, kCGKeyboardEventAutorepeat);
		break;
	case kCGEventFlagsChanged:
		e.kind = MS_EV_FLAGS;
		e.keycode = (int32_t)CGEventGetIntegerValueField(event, kCGKeyboardEventKeycode);
		if (grabbed && e.keycode == MS_KVK_CAPSLOCK) {
			e.caps_restore = atomic_load(&g_caps_saved);
		}
		break;
	case MS_NX_SYSDEFINED:
		// Media / volume / brightness / illumination / eject keys (subtype
		// 8) and the aux mouse-button companion events (subtype 7). Other
		// subtypes (e.g. the power key) always pass through.
		media_fields(event, &e);
		if (e.subtype == MS_NX_SUBTYPE_AUX_CONTROL_BUTTONS) {
			e.kind = MS_EV_SYSDEF;
		} else if (e.subtype != MS_NX_SUBTYPE_AUX_MOUSE_BUTTONS) {
			suppressible = 0;
		}
		break;
	default:
		// Gesture / tablet events: never reported, only suppressed while
		// grabbed so trackpad pinches and swipes don't act locally.
		break;
	}

	if (e.kind != MS_EV_NONE) {
		msGoTapEvent(&e);
	}

	// A Caps Lock press while grabbed has already toggled the system lock
	// state (and the LED) upstream of the tap; suppressing the event does not
	// undo that. Put it back to what it was when the grab started. Only when
	// the event shows it differs, so a flagsChanged generated by the restore
	// itself cannot loop.
	if (e.caps_restore >= 0) {
		int now = (e.flags & kCGEventFlagMaskAlphaShift) ? 1 : 0;
		if (now != e.caps_restore) {
			caps_lock_set(e.caps_restore);
		}
	}

	// Re-read: a grab that started during the callback applies immediately.
	if (suppressible && atomic_load(&g_grabbed)) {
		return NULL;
	}
	return event;
}

static CGEventMask tap_mask(void) {
	CGEventMask m = 0;
	m |= CGEventMaskBit(kCGEventMouseMoved);
	m |= CGEventMaskBit(kCGEventLeftMouseDragged);
	m |= CGEventMaskBit(kCGEventRightMouseDragged);
	m |= CGEventMaskBit(kCGEventOtherMouseDragged);
	m |= CGEventMaskBit(kCGEventLeftMouseDown);
	m |= CGEventMaskBit(kCGEventLeftMouseUp);
	m |= CGEventMaskBit(kCGEventRightMouseDown);
	m |= CGEventMaskBit(kCGEventRightMouseUp);
	m |= CGEventMaskBit(kCGEventOtherMouseDown);
	m |= CGEventMaskBit(kCGEventOtherMouseUp);
	m |= CGEventMaskBit(kCGEventScrollWheel);
	m |= CGEventMaskBit(kCGEventKeyDown);
	m |= CGEventMaskBit(kCGEventKeyUp);
	m |= CGEventMaskBit(kCGEventFlagsChanged);
	// NSEventTypeSystemDefined: media, volume, brightness and keyboard
	// illumination keys. Suppressed while grabbed (volume keys forwarded).
	m |= ((CGEventMask)1) << MS_NX_SYSDEFINED;
	// Trackpad gesture event types (NSEventType values, delivered through
	// taps as the same numbers): rotate 18, begin/end gesture 19/20,
	// gesture 29, magnify 30, swipe 31, smart magnify 32, pressure 34.
	// Only used for suppression while grabbed.
	static const int gestures[] = {18, 19, 20, 29, 30, 31, 32, 34};
	for (size_t i = 0; i < sizeof gestures / sizeof gestures[0]; i++) {
		m |= ((CGEventMask)1) << gestures[i];
	}
	return m;
}

int ms_tap_create(void) {
	CGEventMask mask = tap_mask();
	// Prefer the HID-level tap (sees events before any session-level
	// processing, so suppression is total); fall back to the session tap.
	CFMachPortRef tap = CGEventTapCreate(kCGHIDEventTap, kCGHeadInsertEventTap,
	                                     kCGEventTapOptionDefault, mask, ms_tap_cb, NULL);
	if (!tap) {
		tap = CGEventTapCreate(kCGSessionEventTap, kCGHeadInsertEventTap,
		                       kCGEventTapOptionDefault, mask, ms_tap_cb, NULL);
	}
	if (!tap) {
		return -1;
	}
	CFRunLoopSourceRef src = CFMachPortCreateRunLoopSource(kCFAllocatorDefault, tap, 0);
	if (!src) {
		CFMachPortInvalidate(tap);
		CFRelease(tap);
		return -2;
	}
	CFRunLoopRef rl = CFRunLoopGetCurrent();
	CFRunLoopAddSource(rl, src, kCFRunLoopCommonModes);

	g_tap = tap;
	g_tap_src = src;
	atomic_store(&g_stop, 0);
	pthread_mutex_lock(&g_rl_lock);
	g_runloop = (CFRunLoopRef)CFRetain(rl);
	pthread_mutex_unlock(&g_rl_lock);

	CGEventTapEnable(tap, true);
	return 0;
}

void ms_tap_run(void) {
	// Run in bounded slices so a stop requested between slices (when
	// CFRunLoopStop has nothing to wake) is still noticed.
	while (!atomic_load(&g_stop)) {
		@autoreleasepool {
			CFRunLoopRunInMode(kCFRunLoopDefaultMode, 0.5, false);
		}
	}

	pthread_mutex_lock(&g_rl_lock);
	CFRunLoopRef rl = g_runloop;
	g_runloop = NULL;
	pthread_mutex_unlock(&g_rl_lock);

	if (g_tap) {
		CGEventTapEnable(g_tap, false);
	}
	if (rl && g_tap_src) {
		CFRunLoopRemoveSource(rl, g_tap_src, kCFRunLoopCommonModes);
	}
	if (g_tap_src) {
		CFRelease(g_tap_src);
		g_tap_src = NULL;
	}
	if (g_tap) {
		CFMachPortInvalidate(g_tap);
		CFRelease(g_tap);
		g_tap = NULL;
	}
	if (rl) {
		CFRelease(rl);
	}
}

void ms_tap_stop(void) {
	atomic_store(&g_stop, 1);
	pthread_mutex_lock(&g_rl_lock);
	if (g_runloop) {
		CFRunLoopStop(g_runloop); // thread-safe; wakes the loop
	}
	pthread_mutex_unlock(&g_rl_lock);
}

uint64_t ms_tap_reenables(void) {
	return (uint64_t)atomic_load(&g_reenables);
}

// ---------------------------------------------------------------------------
// Grab / cursor

// By default the window server only honours CGDisplayHideCursor for the
// frontmost app. The private CGS connection property "SetsCursorInBackground"
// lifts that restriction. It is resolved with dlsym so a future macOS that
// drops it just leaves the cursor visible instead of failing to load/link.
static void enable_background_cursor(void) {
	static int done; // guarded by the Go-side grab mutex
	if (done) {
		return;
	}
	done = 1;

	typedef int (*conn_fn)(void);
	typedef int32_t (*setprop_fn)(int, int, CFStringRef, CFTypeRef);
	conn_fn conn = (conn_fn)dlsym(RTLD_DEFAULT, "_CGSDefaultConnection");
	if (!conn) {
		conn = (conn_fn)dlsym(RTLD_DEFAULT, "CGSMainConnectionID");
	}
	setprop_fn setprop = (setprop_fn)dlsym(RTLD_DEFAULT, "CGSSetConnectionProperty");
	if (!conn || !setprop) {
		return;
	}
	int cid = conn();
	if (cid == 0) {
		return;
	}
	CFStringRef key = CFStringCreateWithCString(kCFAllocatorDefault, "SetsCursorInBackground",
	                                            kCFStringEncodingUTF8);
	if (!key) {
		return;
	}
	setprop(cid, cid, key, kCFBooleanTrue);
	CFRelease(key);
}

void ms_set_park(double x, double y) {
	atomic_store_explicit(&g_park_x, x, memory_order_relaxed);
	atomic_store_explicit(&g_park_y, y, memory_order_relaxed);
}

void ms_set_grab(int on, double x, double y) {
	if (on) {
		ms_set_park(x, y);
		if (!atomic_load(&g_grabbed)) {
			// Remember the Caps Lock state the Mac had before the grab; the
			// tap restores it after every Caps Lock press while grabbed.
			atomic_store(&g_caps_saved, caps_lock_get());
		}
		// Suppress first so nothing leaks to local apps while we park.
		atomic_store(&g_grabbed, 1);
		enable_background_cursor();
		CGWarpMouseCursorPosition(CGPointMake(x, y));
		// Disassociating freezes the cursor while the tap keeps receiving
		// relative deltas. It also cancels the ~0.25 s local-event
		// suppression that a warp normally triggers.
		CGAssociateMouseAndMouseCursorPosition(false);
		if (!g_hidden && CGDisplayHideCursor(kCGDirectMainDisplay) == kCGErrorSuccess) {
			g_hidden = 1;
		}
	} else {
		// Clear the flag FIRST: from here on the tap no longer re-pins, so
		// it cannot disassociate the mouse after we re-associate it below
		// (and a re-pin already in flight re-checks the flag and undoes
		// itself). Always re-associate and show, even if we think we are not
		// grabbed: the user must never be left with a frozen or hidden mouse.
		atomic_store(&g_grabbed, 0);
		CGAssociateMouseAndMouseCursorPosition(true);
		if (g_hidden) {
			CGDisplayShowCursor(kCGDirectMainDisplay);
			g_hidden = 0;
		}
		int saved = atomic_exchange(&g_caps_saved, -1);
		if (saved >= 0) {
			int now = caps_lock_get();
			if (now >= 0 && now != saved) {
				caps_lock_set(saved);
			}
		}
	}
}

void ms_warp(double x, double y) {
	CGWarpMouseCursorPosition(CGPointMake(x, y));
	if (atomic_load(&g_grabbed)) {
		ms_set_park(x, y);
		CGAssociateMouseAndMouseCursorPosition(false);
	} else {
		// Re-associating immediately after a warp cancels the local event
		// suppression interval, so the user's next motion isn't swallowed.
		CGAssociateMouseAndMouseCursorPosition(true);
	}
}

int ms_displays(double *out, int max) {
	enum { kMax = 32 };
	CGDirectDisplayID ids[kMax];
	uint32_t n = 0;
	if (!out || max <= 0) {
		return -1;
	}
	if (CGGetActiveDisplayList(kMax, ids, &n) != kCGErrorSuccess) {
		return -1;
	}
	int count = 0;
	for (uint32_t i = 0; i < n && count < max; i++) {
		CGRect b = CGDisplayBounds(ids[i]);
		out[count * 4 + 0] = CGRectGetMinX(b);
		out[count * 4 + 1] = CGRectGetMinY(b);
		out[count * 4 + 2] = CGRectGetMaxX(b);
		out[count * 4 + 3] = CGRectGetMaxY(b);
		count++;
	}
	return count;
}

int ms_cursor_pos(double *x, double *y) {
	// CGEventCreate(NULL) can wait indefinitely for WindowServer when a
	// headless/sandboxed process has no display connection. Detect that
	// before asking the server for its current event state.
	CGDirectDisplayID display;
	uint32_t count = 0;
	if (CGGetActiveDisplayList(1, &display, &count) != kCGErrorSuccess || count == 0) {
		*x = 0;
		*y = 0;
		return -1;
	}
	CGEventRef e = CGEventCreate(NULL);
	if (!e) {
		*x = 0;
		*y = 0;
		return -1;
	}
	CGPoint p = CGEventGetLocation(e);
	CFRelease(e);
	*x = p.x;
	*y = p.y;
	return 0;
}

uint64_t ms_current_flags(void) {
	return (uint64_t)CGEventSourceFlagsState(kCGEventSourceStateHIDSystemState);
}

double ms_double_click_interval(void) {
	return atomic_load(&click_interval);
}

int ms_key_state(int keycode) {
	if (keycode < 0 || keycode > 0xFFFF) {
		return 0;
	}
	// The state query waits on WindowServer. With no accessible displays
	// there is no physical input state to query (e.g. sandboxed tests).
	CGDirectDisplayID display;
	uint32_t count = 0;
	if (CGGetActiveDisplayList(1, &display, &count) != kCGErrorSuccess || count == 0) return 0;
	return CGEventSourceKeyState(kCGEventSourceStateHIDSystemState, (CGKeyCode)keycode) ? 1 : 0;
}

int ms_secure_input(void) {
	return IsSecureEventInputEnabled() ? 1 : 0;
}

int ms_secure_input_pid(char *name, int name_len) {
	if (name && name_len > 0) {
		name[0] = 0;
	}
	int pid = 0;
	CFDictionaryRef d = CGSessionCopyCurrentDictionary();
	if (!d) {
		return 0;
	}
	// Undocumented but long-standing key; absent when nobody holds it.
	CFNumberRef n = (CFNumberRef)CFDictionaryGetValue(d, CFSTR("kCGSSessionSecureInputPID"));
	if (n && CFGetTypeID(n) == CFNumberGetTypeID()) {
		CFNumberGetValue(n, kCFNumberIntType, &pid);
	}
	CFRelease(d);
	if (pid > 0 && name && name_len > 1) {
		if (proc_name(pid, name, (uint32_t)name_len) <= 0) {
			name[0] = 0;
		}
		name[name_len - 1] = 0;
	}
	return pid > 0 ? pid : 0;
}

// ---------------------------------------------------------------------------
// Injection

void *ms_source_create(void) {
	CGEventSourceRef src = CGEventSourceCreate(kCGEventSourceStateHIDSystemState);
	if (!src) {
		return NULL;
	}
	// Tags every event created from this source; we also set it explicitly
	// per event in tag_and_post in case a field gets reset.
	CGEventSourceSetUserData(src, MS_EVENT_MAGIC);
	// Without this, posting from this source (and warps) would suppress local
	// hardware events for 0.25 s, freezing the real mouse after each warp.
	CGEventSourceSetLocalEventsSuppressionInterval(src, 0.0);
	CGEventSourceSetLocalEventsFilterDuringSuppressionState(
	    src, kCGEventFilterMaskPermitAllEvents, kCGEventSuppressionStateSuppressionInterval);
	CGEventSourceSetLocalEventsFilterDuringSuppressionState(
	    src, kCGEventFilterMaskPermitAllEvents, kCGEventSuppressionStateRemoteMouseDrag);
	return (void *)src;
}

void ms_source_release(void *src) {
	if (src) {
		CFRelease((CGEventSourceRef)src);
	}
}

static void tag_and_post(CGEventRef ev, uint64_t flags) {
	CGEventSetIntegerValueField(ev, kCGEventSourceUserData, MS_EVENT_MAGIC);
	CGEventSetFlags(ev, (CGEventFlags)flags);
	CGEventPost(kCGHIDEventTap, ev);
	CFRelease(ev);
}

int ms_post_mouse(void *src, int type, int button, double x, double y, int64_t click_state, uint64_t flags) {
	CGPoint cur = CGPointMake(x, y);
	CGEventRef probe = CGEventCreate(NULL);
	if (probe) {
		cur = CGEventGetLocation(probe);
		CFRelease(probe);
	}
	CGEventRef ev = CGEventCreateMouseEvent((CGEventSourceRef)src, (CGEventType)type,
	                                        CGPointMake(x, y), (CGMouseButton)button);
	if (!ev) {
		return -1;
	}
	switch (type) {
	case kCGEventMouseMoved:
	case kCGEventLeftMouseDragged:
	case kCGEventRightMouseDragged:
	case kCGEventOtherMouseDragged:
		// Apps that read relative motion (games, 3D viewports, drag
		// thresholds) look at these rather than at the location.
		CGEventSetDoubleValueField(ev, kCGMouseEventDeltaX, x - cur.x);
		CGEventSetDoubleValueField(ev, kCGMouseEventDeltaY, y - cur.y);
		break;
	default:
		break;
	}
	if (click_state > 0) {
		CGEventSetIntegerValueField(ev, kCGMouseEventClickState, click_state);
	}
	tag_and_post(ev, flags);
	return 0;
}

int ms_post_key(void *src, int keycode, int down, int flags_changed, int autorepeat, uint64_t flags) {
	CGEventRef ev = CGEventCreateKeyboardEvent((CGEventSourceRef)src, (CGKeyCode)keycode, down ? true : false);
	if (!ev) {
		return -1;
	}
	if (flags_changed) {
		// Real modifier keys arrive as flagsChanged, not keyDown/keyUp;
		// many apps only track modifiers through flagsChanged.
		CGEventSetType(ev, kCGEventFlagsChanged);
	} else if (down && autorepeat) {
		// Apps tell a held key from fresh presses by this field
		// (NSEvent.isARepeat): press-and-hold accents, hold-to-quit, games.
		CGEventSetIntegerValueField(ev, kCGKeyboardEventAutorepeat, 1);
	}
	tag_and_post(ev, flags);
	return 0;
}

int ms_post_media(int nx_key, int down, int repeat) {
	if (nx_key < 0 || nx_key > 0xFFFF) {
		return -1;
	}
	int k = nx_key == 0 ? 0 : nx_key == 1 ? 1 : nx_key == 7 ? 2 : -1;
	if (k < 0 || !atomic_load(&input_appkit_ready)) return -1;
	CGEventRef cg = media_templates[k][down != 0][repeat != 0];
	CGEventRef copy = cg ? CGEventCreateCopy(cg) : NULL;
	if (!copy) {
		return -1;
	}
	CGEventSetIntegerValueField(copy, kCGEventSourceUserData, MS_EVENT_MAGIC);
	CGEventPost(kCGHIDEventTap, copy);
	CFRelease(copy);
	return 0;
}

int ms_post_scroll(void *src, int unit, int32_t vertical, int32_t horizontal, uint64_t flags) {
	CGScrollEventUnit u = unit == MS_SCROLL_LINE ? kCGScrollEventUnitLine : kCGScrollEventUnitPixel;
	CGEventRef ev = CGEventCreateScrollWheelEvent2((CGEventSourceRef)src, u, 2, vertical, horizontal, 0);
	if (!ev) {
		return -1;
	}
	tag_and_post(ev, flags);
	return 0;
}

// ms_tap_probe reports whether this process may create an active HID event
// tap right now. Newer macOS versions grant input control through "System &
// App Protection Override", which the older Accessibility / Input Monitoring
// preflight calls do not report, so actually trying is the reliable test.
static CGEventRef ms_probe_cb(CGEventTapProxy p, CGEventType t, CGEventRef e, void *r) {
	(void)p; (void)t; (void)r;
	return e;
}
int ms_tap_probe(void) {
	CFMachPortRef tap = CGEventTapCreate(kCGHIDEventTap, kCGHeadInsertEventTap, kCGEventTapOptionDefault,
	                                     CGEventMaskBit(kCGEventMouseMoved) | CGEventMaskBit(kCGEventKeyDown),
	                                     ms_probe_cb, NULL);
	if (!tap) {
		return 0;
	}
	CFMachPortInvalidate(tap);
	CFRelease(tap);
	return 1;
}
