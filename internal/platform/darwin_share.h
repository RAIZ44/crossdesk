//go:build darwin

#ifndef CROSSDESK_DARWIN_SHARE_H
#define CROSSDESK_DARWIN_SHARE_H

#include <stddef.h>
#include <stdint.h>

int ms_app_is_main_thread(void);
int ms_app_prepare(void);
int ms_app_run(void);
void ms_app_stop(void);
int ms_app_active(void);

typedef struct { void *data; size_t len; } msBytes;
typedef struct { msBytes text, html, rtf, png, files; } msClipboard;
// Buffers returned by read are C-owned; release even after a failed read.
void ms_clipboard_free(msClipboard *clip);
int ms_clipboard_read(msClipboard *clip);
int ms_clipboard_write(const msClipboard *clip);
uint64_t ms_clipboard_seq(void);
void ms_drag_observe_left(int held);
// Read only changeCount on main, with a 5ms bound. Never read promised data
// on the tap thread. Returns 0 when the baseline cannot be determined.
int ms_drag_baseline(uint64_t *seq);

enum { MS_DRAG_PENDING, MS_DRAG_ARMED, MS_DRAG_STARTED, MS_DRAG_ENDED, MS_DRAG_FAILED };
// Requests own copies of paths (NUL-separated UTF-8 absolute paths).
// All UI setup/teardown is asynchronous; status is safe from any thread.
void *ms_drag_prepare(const void *paths, size_t len, double x, double y);
int ms_drag_status(void *request);
void ms_drag_disarm(void *request);
void ms_drag_abort(void *request);
void ms_drag_release(void *request);

#endif
