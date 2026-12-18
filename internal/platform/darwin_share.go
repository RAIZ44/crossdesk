//go:build darwin

package platform

/*
#include <stdlib.h>
#include "darwin_bridge.h"
#include "darwin_share.h"
*/
import "C"

import (
	"errors"
	"fmt"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/RAIZ44/crossdesk/internal/keymap"
)

var darwinDragPasteboard atomic.Pointer[darwinDragSnapshot]

// msGoDragPasteboard publishes immutable snapshots from the main-thread
// timer. DraggedFiles reads only this cache; it never waits on AppKit or
// another application's pasteboard provider.
//
//export msGoDragPasteboard
func msGoDragPasteboard(seq C.uint64_t, data unsafe.Pointer, size C.size_t) {
	snapshot := &darwinDragSnapshot{seq: uint64(seq)}
	if size > 0 && size <= 1<<30 && data != nil {
		paths, err := darwinDecodePaths(unsafe.Slice((*byte)(data), int(size)))
		if err == nil {
			snapshot.paths = paths
		}
	}
	darwinDragPasteboard.Store(snapshot)
}

func (p *darwinPlatform) observeDragButton(down bool) {
	C.ms_drag_observe_left(cbool(down))
	if !down {
		p.dragPress.Store(nil)
		return
	}
	var seq C.uint64_t
	if C.ms_drag_baseline(&seq) == 0 {
		p.dragPress.Store(nil)
		return
	}
	p.recordDragPress(uint64(seq))
}

func (p *darwinPlatform) recordDragPress(seq uint64) {
	p.dragPress.Store(&darwinDragSnapshot{seq: seq})
}

func (p *darwinPlatform) ClipboardSeq() uint64 { return uint64(C.ms_clipboard_seq()) }

func (p *darwinPlatform) ReadClipboard() (ClipData, error) {
	var c C.msClipboard
	defer C.ms_clipboard_free(&c)
	if rc := C.ms_clipboard_read(&c); rc != 0 {
		return ClipData{}, darwinAppKitError("read clipboard", int(rc))
	}
	read := func(b C.msBytes) ([]byte, error) {
		if b.len > C.size_t(^uint(0)>>1) || (b.len > 0 && b.data == nil) {
			return nil, errors.New("platform: clipboard representation too large or invalid")
		}
		if b.len == 0 {
			return nil, nil
		}
		return append([]byte(nil), unsafe.Slice((*byte)(b.data), int(b.len))...), nil
	}
	var out ClipData
	fields := []struct {
		in  C.msBytes
		out *[]byte
	}{{c.rtf, &out.RTF}, {c.png, &out.PNG}}
	for _, field := range fields {
		data, err := read(field.in)
		if err != nil {
			return ClipData{}, err
		}
		*field.out = data
	}
	text, err := read(c.text)
	if err != nil {
		return ClipData{}, err
	}
	html, err := read(c.html)
	if err != nil {
		return ClipData{}, err
	}
	files, err := read(c.files)
	if err != nil {
		return ClipData{}, err
	}
	out.Text, out.HTML = string(text), string(html)
	out.Files, err = darwinDecodePaths(files)
	return out, err
}

func darwinAppKitError(action string, rc int) error {
	if rc == -2 {
		return fmt.Errorf("platform: %s requires platform.Main to be running", action)
	}
	return fmt.Errorf("platform: could not %s", action)
}

func (p *darwinPlatform) WriteClipboard(clip ClipData) error {
	files, err := darwinEncodePaths(clip.Files)
	if err != nil {
		return err
	}
	// Text from Windows uses CRLF; macOS apps expect LF. RTF and image
	// payloads are binary and must not pass through string normalization.
	var c C.msClipboard
	defer C.ms_clipboard_free(&c)
	for _, field := range []struct {
		data []byte
		out  *C.msBytes
	}{
		{[]byte(darwinNormalizeText(clip.Text)), &c.text},
		{[]byte(darwinNormalizeText(clip.HTML)), &c.html},
		{clip.RTF, &c.rtf}, {clip.PNG, &c.png}, {files, &c.files},
	} {
		if len(field.data) == 0 {
			continue
		}
		field.out.data = C.malloc(C.size_t(len(field.data)))
		if field.out.data == nil {
			return errors.New("platform: could not allocate clipboard representation")
		}
		field.out.len = C.size_t(len(field.data))
		copy(unsafe.Slice((*byte)(field.out.data), len(field.data)), field.data)
	}
	if rc := C.ms_clipboard_write(&c); rc != 0 {
		return darwinAppKitError("write clipboard", int(rc))
	}
	return nil
}

func (p *darwinPlatform) DraggedFiles() ([]string, bool) {
	press := p.dragPress.Load()
	paths, ok := darwinObservedFiles(press, darwinDragPasteboard.Load())
	// A release racing the copy invalidates the observation. Every press
	// uses a distinct pointer, so a quick release/repress also invalidates it.
	if p.dragPress.Load() != press {
		return nil, false
	}
	return paths, ok
}

// escapeLocked bypasses injected-key state: a local cancellation must not
// release a remote Escape key or change the injected modifier bookkeeping.
func (p *darwinPlatform) escapeLocked() error {
	if p.src == nil {
		return errClosed
	}
	kc, _ := keymap.HIDToMac(keymap.KeyEscape)
	down := C.ms_post_key(p.src, C.int(kc), 1, 0, 0, 0)
	up := C.ms_post_key(p.src, C.int(kc), 0, 0, 0, 0)
	if down != 0 || up != 0 {
		return errEventCreate
	}
	return nil
}

func (p *darwinPlatform) CancelLocalDrag() error {
	p.observeDragButton(false)
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.escapeLocked()
}

// BeginDrag waits for the view's willBegin callback, rather than for
// beginDraggingSession to return (it may run a nested tracking loop).
func (p *darwinPlatform) BeginDrag(paths []string) error {
	data, err := darwinEncodePaths(paths)
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return errors.New("platform: BeginDrag needs at least one file")
	}
	p.dragMu.Lock()
	defer p.dragMu.Unlock()
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return errClosed
	}
	if p.dragRequest != nil {
		state := C.ms_drag_status(p.dragRequest)
		if state != C.MS_DRAG_ENDED && state != C.MS_DRAG_FAILED {
			p.mu.Unlock()
			return errors.New("platform: a drag is already active")
		}
		C.ms_drag_release(p.dragRequest)
		p.dragRequest = nil
	}
	if p.injButtons != 0 {
		p.mu.Unlock()
		return errors.New("platform: cannot begin a drag while an injected button is held")
	}
	if C.ms_app_active() == 0 {
		p.mu.Unlock()
		return darwinAppKitError("begin drag", -2)
	}
	if C.ms_post_access(0) == 0 {
		p.mu.Unlock()
		return errors.New("platform: BeginDrag requires Accessibility permission in System Settings > Privacy & Security")
	}
	pos, err := p.CursorPos()
	if err != nil {
		p.mu.Unlock()
		return err
	}
	request := C.ms_drag_prepare(unsafe.Pointer(&data[0]), C.size_t(len(data)), C.double(pos.X), C.double(pos.Y))
	if request == nil {
		p.mu.Unlock()
		return errors.New("platform: could not create drag request")
	}
	p.dragRequest = request
	p.mu.Unlock()

	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	posted := false
	for {
		state := C.ms_drag_status(request)
		if state == C.MS_DRAG_STARTED {
			return nil
		}
		if state == C.MS_DRAG_FAILED || state == C.MS_DRAG_ENDED {
			return errors.Join(errors.New("platform: AppKit could not start the drag"), p.cancelDragLocked(posted))
		}
		if state == C.MS_DRAG_ARMED && !posted {
			// Use the same bookkeeping and event type as InjectButton, so
			// subsequent moves are LeftMouseDragged and drop is LeftMouseUp.
			p.mu.Lock()
			p.clicks = clickTracker{}
			clicks := p.clicks.down(BtnLeft, pos, time.Now(), 500*time.Millisecond)
			err = p.postButtonLocked(cgLeftMouseDown, 0, true, pos, clicks)
			p.mu.Unlock()
			if err != nil {
				return errors.Join(err, p.cancelDragLocked(false))
			}
			posted = true
		}
		select {
		case <-tick.C:
		case <-deadline.C:
			return errors.Join(errors.New("platform: timed out starting macOS drag after 1s"), p.cancelDragLocked(posted))
		}
	}
}

// cancelDragLocked needs dragMu; it takes mu only around injection. Never
// wait for AppKit while holding the input-state lock.
func (p *darwinPlatform) cancelDragLocked(escape bool) error {
	if p.dragRequest == nil {
		return nil
	}
	C.ms_drag_disarm(p.dragRequest)
	p.mu.Lock()
	defer p.mu.Unlock()
	var errs []error
	if escape {
		if err := p.escapeLocked(); err != nil {
			errs = append(errs, err)
		}
	}
	if p.injButtons&1 != 0 {
		pos, err := p.CursorPos()
		if err == nil {
			err = p.postButtonLocked(cgLeftMouseUp, 0, false, pos, p.clicks.up(BtnLeft))
		}
		if err != nil {
			// Retain the down bit on failure, so Close can retry the release.
			errs = append(errs, err)
		}
	}
	C.ms_drag_abort(p.dragRequest) // hide only after Escape and button-up
	if p.injButtons&1 == 0 {
		C.ms_drag_release(p.dragRequest)
		p.dragRequest = nil
	}
	return errors.Join(errs...)
}

func (p *darwinPlatform) CancelDrag() error {
	p.dragMu.Lock()
	defer p.dragMu.Unlock()
	if p.dragRequest == nil {
		return nil
	}
	state := C.ms_drag_status(p.dragRequest)
	return p.cancelDragLocked(state != C.MS_DRAG_ENDED)
}

// DragEnded lets core detect an OS-side cancellation without extending the
// fixed Platform contract. A successful drop clears core's drag first.
func (p *darwinPlatform) DragEnded() bool {
	p.dragMu.Lock()
	defer p.dragMu.Unlock()
	return p.dragRequest != nil && C.ms_drag_status(p.dragRequest) == C.MS_DRAG_ENDED
}
