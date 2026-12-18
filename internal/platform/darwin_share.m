//go:build darwin

// AppKit ownership lives here. Unlike the input tap bridge, this file keeps
// panels across autorelease pools and releases them explicitly (no ARC).
#import <AppKit/AppKit.h>
#include <dispatch/dispatch.h>
#include <pthread.h>
#include <stdatomic.h>
#include <stdlib.h>
#include <string.h>
#include "darwin_share.h"
#include "darwin_bridge.h"
#include "_cgo_export.h"

static atomic_int app_active;
static atomic_int app_stop_requested;
static NSTimer *drag_timer;
static NSInteger drag_sequence;
static BOOL drag_paths_ready;
static atomic_int physical_left;

static int on_main(void (^work)(void)) {
	if (!atomic_load(&app_active)) return -2;
	if (pthread_main_np()) {
		@autoreleasepool { work(); }
	} else {
		dispatch_sync(dispatch_get_main_queue(), ^{ @autoreleasepool { work(); } });
	}
	return 0;
}

static BOOL copy_bytes(msBytes *out, NSData *data) {
	out->data = NULL;
	out->len = data.length;
	if (!out->len) return YES;
	out->data = malloc(out->len);
	if (!out->data) return NO;
	memcpy(out->data, data.bytes, out->len);
	return YES;
}

static NSData *bytes_data(msBytes bytes) {
	return [NSData dataWithBytes:bytes.data length:bytes.len];
}

static NSArray<NSURL *> *file_urls(NSPasteboard *pb) {
	return [pb readObjectsForClasses:@[[NSURL class]]
	                        options:@{NSPasteboardURLReadingFileURLsOnlyKey:@YES}];
}

static NSData *encode_urls(NSArray<NSURL *> *urls) {
	NSMutableData *data = [NSMutableData data];
	for (NSURL *url in urls) {
		if (!url.isFileURL || !url.path.isAbsolutePath) continue;
		NSData *path = [url.path dataUsingEncoding:NSUTF8StringEncoding];
		if (!path.length) continue;
		[data appendData:path];
		const char nul = 0;
		[data appendBytes:&nul length:1];
	}
	return data;
}

static NSArray<NSURL *> *decode_urls(NSData *data) {
	NSMutableArray<NSURL *> *urls = [NSMutableArray array];
	const char *p = data.bytes;
	size_t left = data.length;
	while (left) {
		const char *end = memchr(p, 0, left);
		if (!end || end == p) return nil;
		NSString *path = [[[NSString alloc] initWithBytes:p length:(size_t)(end-p)
		                                       encoding:NSUTF8StringEncoding] autorelease];
		if (!path.isAbsolutePath || ![[NSFileManager defaultManager] fileExistsAtPath:path]) return nil;
		[urls addObject:[NSURL fileURLWithPath:path]];
		size_t n = (size_t)(end-p) + 1;
		p += n;
		left -= n;
	}
	return urls;
}

static void sample_drag_pasteboard(BOOL initial) {
	@try {
		NSPasteboard *pb = [NSPasteboard pasteboardWithName:NSPasteboardNameDrag];
		NSInteger seq = pb.changeCount;
		if (initial || seq != drag_sequence) {
			// A provider may populate file URLs after claiming the pasteboard.
			// Publish the sequence first so physical downs have a fresh baseline.
			msGoDragPasteboard((uint64_t)seq, NULL, 0);
			drag_sequence = seq;
			drag_paths_ready = NO;
		}
		// Do not ask another app to provide drag data while no physical
		// drag is possible. changeCount alone is cheap and updates baselines.
		if (!atomic_load(&physical_left) || drag_paths_ready) return;
		NSData *paths = encode_urls(file_urls(pb));
		if (pb.changeCount != seq) return; // never mix two different drags
		if (paths.length) {
			msGoDragPasteboard((uint64_t)seq, (void *)paths.bytes, paths.length);
			drag_paths_ready = YES;
		}
	} @catch (NSException *exception) {
		(void)exception; // inaccessible/promised pasteboard: try next tick
	}
}

int ms_app_is_main_thread(void) { return pthread_main_np() != 0; }
int ms_app_active(void) { return atomic_load(&app_active); }
void ms_drag_observe_left(int held) { atomic_store(&physical_left, held != 0); }

typedef struct {
	atomic_int refs;
	dispatch_semaphore_t ready;
	uint64_t seq;
	int ok;
} MSDragBaseline;

static void baseline_release(MSDragBaseline *r) {
	if (atomic_fetch_sub(&r->refs, 1) == 1) {
		dispatch_release(r->ready);
		free(r);
	}
}

int ms_drag_baseline(uint64_t *seq) {
	if (!seq || !ms_app_active()) return 0;
	MSDragBaseline *r = calloc(1, sizeof *r);
	if (!r) return 0;
	atomic_init(&r->refs, 2); // caller plus queued block (which may run late)
	r->ready = dispatch_semaphore_create(0);
	if (!r->ready) { free(r); return 0; }
	dispatch_async(dispatch_get_main_queue(), ^{ @autoreleasepool {
		@try {
			r->seq = (uint64_t)[NSPasteboard pasteboardWithName:NSPasteboardNameDrag].changeCount;
			r->ok = 1;
		} @catch (NSException *exception) { (void)exception; }
		dispatch_semaphore_signal(r->ready);
		baseline_release(r);
	} });
	// The original down is still in the Go tap callback, so Finder cannot
	// start this drag before we have the baseline. If main is busy, decline
	// detection for this press instead of guessing from a stale snapshot.
	long timeout = dispatch_semaphore_wait(r->ready, dispatch_time(DISPATCH_TIME_NOW, 5 * NSEC_PER_MSEC));
	int ok = timeout == 0 && r->ok;
	if (ok) *seq = r->seq;
	baseline_release(r);
	return ok;
}

int ms_app_prepare(void) {
	if (!pthread_main_np()) return -1;
	@autoreleasepool {
		@try {
			NSApplication *app = [NSApplication sharedApplication];
			// LSUIElement bundles may already be accessory apps, so the setter can return NO.
			[app setActivationPolicy:NSApplicationActivationPolicyAccessory];
			if ([app activationPolicy] != NSApplicationActivationPolicyAccessory) return -3;
			[app finishLaunching];
			ms_input_appkit_prepare();
			atomic_store(&app_active, 1);
			sample_drag_pasteboard(YES);
			drag_timer = [[NSTimer timerWithTimeInterval:0.01 repeats:YES block:^(NSTimer *timer) {
				(void)timer;
				@autoreleasepool { sample_drag_pasteboard(NO); }
			}] retain];
			[[NSRunLoop mainRunLoop] addTimer:drag_timer forMode:NSRunLoopCommonModes];
			return 0;
		} @catch (NSException *exception) {
			(void)exception;
			atomic_store(&app_active, 0);
			return -1;
		}
	}
}

int ms_app_run(void) {
	int result = 0;
	@autoreleasepool {
		@try {
			if (!atomic_load(&app_stop_requested)) [NSApp run];
		} @catch (NSException *exception) {
			(void)exception;
			result = -1;
		}
		atomic_store(&app_active, 0);
		[drag_timer invalidate];
		[drag_timer release];
		drag_timer = nil;
	}
	return result;
}

static void stop_when_running(void) {
	if (!atomic_load(&app_active)) return;
	if (![NSApp isRunning]) {
		// Main-queue blocks can run during startup before -run sets its
		// running flag. -stop there would be lost; retry after startup.
		dispatch_after(dispatch_time(DISPATCH_TIME_NOW, NSEC_PER_MSEC), dispatch_get_main_queue(), ^{ stop_when_running(); });
		return;
	}
	[NSApp stop:nil];
	NSEvent *wake = [NSEvent otherEventWithType:NSEventTypeApplicationDefined
	                                location:NSZeroPoint modifierFlags:0
	                               timestamp:0 windowNumber:0 context:nil
	                                 subtype:0 data1:0 data2:0];
	[NSApp postEvent:wake atStart:YES];
}

void ms_app_stop(void) {
	atomic_store(&app_stop_requested, 1);
	// Queueing also handles f returning before -run starts. -stop alone
	// does not wake nextEventMatchingMask, so post a harmless app event.
	dispatch_async(dispatch_get_main_queue(), ^{
		@autoreleasepool { stop_when_running(); }
	});
}

void ms_clipboard_free(msClipboard *c) {
	if (!c) return;
	free(c->text.data); free(c->html.data); free(c->rtf.data);
	free(c->png.data); free(c->files.data);
	memset(c, 0, sizeof *c);
}

uint64_t ms_clipboard_seq(void) {
	__block uint64_t seq = 0;
	on_main(^{
		@try { seq = (uint64_t)[NSPasteboard generalPasteboard].changeCount; }
		@catch (NSException *exception) { (void)exception; }
	});
	return seq;
}

int ms_clipboard_read(msClipboard *c) {
	if (!c) return -1;
	memset(c, 0, sizeof *c);
	__block int result = -1;
	int rc = on_main(^{
		@try {
			NSPasteboard *pb = [NSPasteboard generalPasteboard];
			NSInteger seq = pb.changeCount;
			NSData *text = [[pb stringForType:NSPasteboardTypeString] dataUsingEncoding:NSUTF8StringEncoding];
			NSData *html = [[pb stringForType:NSPasteboardTypeHTML] dataUsingEncoding:NSUTF8StringEncoding];
			NSData *rtf = [pb dataForType:NSPasteboardTypeRTF];
			NSData *png = [pb dataForType:NSPasteboardTypePNG];
			if (!png) {
				NSData *tiff = [pb dataForType:NSPasteboardTypeTIFF];
				if (tiff) {
					NSBitmapImageRep *rep = [NSBitmapImageRep imageRepWithData:tiff];
					png = [rep representationUsingType:NSBitmapImageFileTypePNG properties:@{}];
					if (!png) return;
				}
			}
			NSData *files = encode_urls(file_urls(pb));
			if (pb.changeCount != seq) return; // clipboard changed during the snapshot
			if (!copy_bytes(&c->text, text) || !copy_bytes(&c->html, html) ||
			    !copy_bytes(&c->rtf, rtf) || !copy_bytes(&c->png, png) ||
			    !copy_bytes(&c->files, files)) return;
			result = 0;
		} @catch (NSException *exception) { (void)exception; }
	});
	return rc ? rc : result;
}

int ms_clipboard_write(const msClipboard *c) {
	if (!c) return -1;
	__block int result = -1;
	int rc = on_main(^{
		@try {
			NSPasteboard *pb = [NSPasteboard generalPasteboard];
			// Construct and validate everything before replacing local content.
			if (c->files.len) {
				NSArray<NSURL *> *urls = decode_urls(bytes_data(c->files));
				if (!urls.count) return;
				NSString *text = c->text.len ? [[[NSString alloc] initWithData:bytes_data(c->text)
				                                                   encoding:NSUTF8StringEncoding] autorelease] : nil;
				if (c->text.len && !text) return;
				[pb clearContents];
				if (![pb writeObjects:urls]) return;
				if (text) {
					// addTypes preserves the file URLs. setString requires its
					// representation to have been declared on the first item.
					[pb addTypes:@[NSPasteboardTypeString] owner:nil];
					if (![pb setString:text forType:NSPasteboardTypeString]) return;
				}
				result = 0;
				return;
			}
			NSPasteboardItem *item = [[[NSPasteboardItem alloc] init] autorelease];
			if (c->text.len && ![item setData:bytes_data(c->text) forType:NSPasteboardTypeString]) return;
			if (c->html.len && ![item setData:bytes_data(c->html) forType:NSPasteboardTypeHTML]) return;
			if (c->rtf.len && ![item setData:bytes_data(c->rtf) forType:NSPasteboardTypeRTF]) return;
			if (c->png.len) {
				NSData *png = bytes_data(c->png);
				NSBitmapImageRep *rep = [NSBitmapImageRep imageRepWithData:png];
				NSData *tiff = [rep representationUsingType:NSBitmapImageFileTypeTIFF properties:@{}];
				if (!tiff || ![item setData:png forType:NSPasteboardTypePNG] ||
				    ![item setData:tiff forType:NSPasteboardTypeTIFF]) return;
			}
			[pb clearContents];
			result = item.types.count == 0 || [pb writeObjects:@[item]] ? 0 : -1;
		} @catch (NSException *exception) { (void)exception; }
	});
	return rc ? rc : result;
}

// ---------------------------------------------------------------------------
// Clipboard

char *ms_clipboard_get(size_t *len) {
	*len = 0;
	__block char *result = NULL;
	on_main(^{
		NSPasteboard *pb = [NSPasteboard generalPasteboard];
		NSString *s = [pb stringForType:NSPasteboardTypeString];
		if (!s) {
			return;
		}
		NSData *d = [s dataUsingEncoding:NSUTF8StringEncoding allowLossyConversion:YES];
		if (!d) {
			return;
		}
		size_t n = (size_t)[d length];
		char *buf = (char *)malloc(n ? n : 1);
		if (!buf) {
			return;
		}
		if (n) {
			memcpy(buf, [d bytes], n);
		}
		*len = n;
		result = buf;
	});
	return result;
}

int ms_clipboard_set(const char *s, size_t len) {
	__block int result = -1;
	int rc = on_main(^{
		NSString *str = [[[NSString alloc] initWithBytes:(s ? s : "")
		                                          length:(s ? len : 0)
		                                        encoding:NSUTF8StringEncoding] autorelease];
		if (!str) {
			return; // not valid UTF-8 (Go sanitizes, so unexpected)
		}
		NSPasteboard *pb = [NSPasteboard generalPasteboard];
		[pb clearContents];
		[pb addTypes:@[NSPasteboardTypeString] owner:nil];
		result = [pb setString:str forType:NSPasteboardTypeString] ? 0 : -1;
	});
	return rc ? rc : result;
}

@class MSFileDragView;
@class MSDragRequest;
static MSDragRequest *live_drag; // main-thread-only, non-owning
@interface MSDragRequest : NSObject {
@public
	atomic_int state;
	atomic_int cancelled;
	NSData *paths;
	NSPanel *panel;
	BOOL sessionHeld;
}
@end
@implementation MSDragRequest
- (void)dealloc {
	if (live_drag == self) live_drag = nil;
	[panel orderOut:nil];
	[panel release];
	[paths release];
	[super dealloc];
}
@end

@interface MSDragPanel : NSPanel
@end
@implementation MSDragPanel
- (BOOL)canBecomeKeyWindow { return NO; }
- (BOOL)canBecomeMainWindow { return NO; }
@end

@interface MSFileDragView : NSView <NSDraggingSource> {
@public
	MSDragRequest *request; // request owns panel and its view
}
@end
@implementation MSFileDragView
- (BOOL)acceptsFirstMouse:(NSEvent *)event { (void)event; return YES; }
- (BOOL)shouldDelayWindowOrderingForEvent:(NSEvent *)event { (void)event; return NO; }
- (void)drawRect:(NSRect)dirty {
	[[NSColor colorWithWhite:0 alpha:0.01] setFill];
	NSRectFill(dirty);
}
- (void)mouseDown:(NSEvent *)event {
	CGEventRef cg = event.CGEvent;
	if (!cg || atomic_load(&request->cancelled) ||
	    CGEventGetIntegerValueField(cg, kCGEventSourceUserData) != MS_EVENT_MAGIC) return;
	MSDragRequest *r = [request retain]; // keep alive across a nested tracking loop
	@try {
		NSArray<NSURL *> *urls = decode_urls(r->paths);
		if (!urls.count) { atomic_store(&r->state, MS_DRAG_FAILED); [r release]; return; }
		NSMutableArray<NSDraggingItem *> *items = [NSMutableArray array];
		for (NSURL *url in urls) {
			NSDraggingItem *item = [[[NSDraggingItem alloc] initWithPasteboardWriter:url] autorelease];
			NSImage *icon = [[NSWorkspace sharedWorkspace] iconForFile:url.path];
			[item setDraggingFrame:NSMakeRect(8, 8, 32, 32) contents:icon];
			[items addObject:item];
		}
		// Some AppKit versions track inside beginDraggingSession; others
		// return while the session is live. Retain until the end callback.
		r->sessionHeld = YES;
		[r retain];
		NSDraggingSession *session = [self beginDraggingSessionWithItems:items event:event source:self];
		if (!session) atomic_store(&r->state, MS_DRAG_FAILED);
		if (!session && r->sessionHeld) { r->sessionHeld = NO; [r release]; }
	} @catch (NSException *exception) {
		(void)exception;
		atomic_store(&r->state, MS_DRAG_FAILED);
		if (r->sessionHeld) { r->sessionHeld = NO; [r release]; }
	}
	[r release];
}
- (NSDragOperation)draggingSession:(NSDraggingSession *)session sourceOperationMaskForDraggingContext:(NSDraggingContext)context {
	(void)session; (void)context;
	return NSDragOperationCopy;
}
- (BOOL)ignoreModifierKeysForDraggingSession:(NSDraggingSession *)session { (void)session; return YES; }
- (void)draggingSession:(NSDraggingSession *)session willBeginAtPoint:(NSPoint)point {
	(void)point;
	session.animatesToStartingPositionsOnCancelOrFail = NO;
	atomic_store(&request->state, MS_DRAG_STARTED);
	if (atomic_load(&request->cancelled)) {
		// A queued mouseDown may race the 1s timeout. Reissue cancellation
		// once the tracking loop exists; an earlier Escape could be lost.
		void *src = ms_source_create();
		if (src) {
			ms_post_key(src, 53, 1, 0, 0, 0);
			ms_post_key(src, 53, 0, 0, 0, 0);
			double x, y;
			if (ms_cursor_pos(&x, &y) == 0) ms_post_mouse(src, kCGEventLeftMouseUp, 0, x, y, 1, 0);
			ms_source_release(src);
		}
	}
}
- (void)draggingSession:(NSDraggingSession *)session endedAtPoint:(NSPoint)point operation:(NSDragOperation)operation {
	(void)session; (void)point; (void)operation;
	atomic_store(&request->state, MS_DRAG_ENDED);
	if (live_drag == request) live_drag = nil;
	[request->panel orderOut:nil];
	if (request->sessionHeld) {
		request->sessionHeld = NO;
		[request autorelease]; // defer destruction until this callback unwinds
	}
}
@end

void *ms_drag_prepare(const void *paths, size_t len, double x, double y) {
	if (!ms_app_active() || !paths || !len) return NULL;
	MSDragRequest *r = [[MSDragRequest alloc] init];
	if (!r) return NULL;
	atomic_init(&r->state, MS_DRAG_PENDING);
	atomic_init(&r->cancelled, 0);
	r->paths = [[NSData alloc] initWithBytes:paths length:len];
	// The copied block retains r, independently of the caller's reference.
	dispatch_async(dispatch_get_main_queue(), ^{ @autoreleasepool {
		if (atomic_load(&r->cancelled)) return;
		@try {
			if (live_drag) { atomic_store(&r->state, MS_DRAG_FAILED); return; }
			if (!decode_urls(r->paths).count) { atomic_store(&r->state, MS_DRAG_FAILED); return; }
			live_drag = r;
			// Quartz has a top-left origin; AppKit has a bottom-left origin.
			// Main-display height (not virtual union height) is the y offset,
			// including for displays above or left of the primary display.
			double top = CGRectGetHeight(CGDisplayBounds(CGMainDisplayID()));
			NSRect frame = NSMakeRect(x - 24, top - y - 24, 48, 48);
			r->panel = [[MSDragPanel alloc] initWithContentRect:frame
			                       styleMask:NSWindowStyleMaskBorderless | NSWindowStyleMaskNonactivatingPanel
			                         backing:NSBackingStoreBuffered defer:NO];
			r->panel.releasedWhenClosed = NO;
			r->panel.opaque = NO;
			r->panel.backgroundColor = [NSColor clearColor];
			r->panel.hasShadow = NO;
			r->panel.hidesOnDeactivate = NO;
			r->panel.level = NSStatusWindowLevel;
			r->panel.collectionBehavior = NSWindowCollectionBehaviorCanJoinAllSpaces | NSWindowCollectionBehaviorFullScreenAuxiliary;
			MSFileDragView *view = [[[MSFileDragView alloc] initWithFrame:NSMakeRect(0, 0, 48, 48)] autorelease];
			view->request = r;
			r->panel.contentView = view;
			[r->panel orderFrontRegardless];
			atomic_store(&r->state, MS_DRAG_ARMED);
		} @catch (NSException *exception) { (void)exception; atomic_store(&r->state, MS_DRAG_FAILED); }
	} });
	return r;
}
int ms_drag_status(void *request) { return atomic_load(&((MSDragRequest *)request)->state); }
void ms_drag_disarm(void *request) {
	MSDragRequest *r = (MSDragRequest *)request;
	atomic_store(&r->cancelled, 1); // late mouseDown must never start a timed-out request
}
void ms_drag_abort(void *request) {
	MSDragRequest *r = (MSDragRequest *)request;
	ms_drag_disarm(request);
	dispatch_async(dispatch_get_main_queue(), ^{
		[r->panel orderOut:nil];
		if (live_drag == r && atomic_load(&r->state) != MS_DRAG_STARTED) live_drag = nil;
	});
}
void ms_drag_release(void *request) {
	MSDragRequest *r = (MSDragRequest *)request;
	dispatch_async(dispatch_get_main_queue(), ^{ [r release]; });
}
