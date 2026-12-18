//go:build windows

package platform

import (
	"errors"
	"runtime"
	"time"
	"unsafe"
)

// winClipMaxUnits bounds how much clipboard text is copied out (UTF-16 code
// units, 32 MiB). The wire protocol caps text far lower; this only guards
// against pathological clipboard contents.
const winClipMaxUnits = 16 << 20

// winOpenClipboard opens the clipboard with owner window `owner`, retrying
// while another process holds it (it is a single global lock that apps take
// briefly). The caller must be locked to its OS thread: the clipboard is
// opened per thread and CloseClipboard must run on the same one.
func winOpenClipboard(owner uintptr) error {
	var err error
	for i := 0; i < 10; i++ {
		r, _, e := procOpenClipboard.Call(owner)
		if uint32(r) != 0 {
			return nil
		}
		err = e
		time.Sleep(20 * time.Millisecond)
	}
	return winCallErr("OpenClipboard", err)
}

// winClipTimeout bounds a clipboard operation (another application holding
// the clipboard, or slow to render delayed data).
const winClipTimeout = 5 * time.Second

var errWinClipTimeout = errors.New("platform: clipboard operation timed out")

// winClipDo runs a clipboard operation with an owner window. It runs on the
// thread of our message-only clipboard window, so the window passed to
// OpenClipboard belongs to the thread that opens the clipboard (then
// EmptyClipboard makes it the owner; SetClipboardData is documented to fail
// for a clipboard emptied while opened with a NULL owner). Without that
// window it runs here, with a NULL owner, which current Windows builds
// tolerate.
func winClipDo(op func(owner uintptr) (string, error)) (string, error) {
	return winClipValue(op)
}

// winClipValue returns through a channel so a late operation cannot race its
// caller after the timeout. In particular, never capture a result variable.
func winClipValue[T any](op func(owner uintptr) (T, error)) (T, error) {
	type result struct {
		s   T
		err error
	}
	winClipboardOwner()
	if t := winClipWnd; t != nil {
		res := make(chan result, 1) // buffered: a late result after a timeout is dropped
		if t.post(func() { s, err := op(t.hwnd); res <- result{s, err} }) {
			timer := time.NewTimer(winClipTimeout)
			defer timer.Stop()
			select {
			case r := <-res:
				return r.s, r.err
			case <-timer.C:
				var zero T
				return zero, errWinClipTimeout
			}
		}
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	return op(0)
}

func winCloseClipboard() {
	_, _, _ = procCloseClipboard.Call()
}

// ClipboardText returns the clipboard's CF_UNICODETEXT as UTF-8 ("" when the
// clipboard holds no text). Line endings are returned unchanged.
func (p *winPlatform) ClipboardText() (string, error) {
	p.clipMu.Lock()
	defer p.clipMu.Unlock()
	return winClipDo(winReadClipboard)
}

func winReadClipboard(owner uintptr) (string, error) {
	if err := winOpenClipboard(owner); err != nil {
		return "", err
	}
	defer winCloseClipboard()

	if r, _, _ := procIsClipboardFormatAvailable.Call(winCFUnicodeText); uint32(r) == 0 {
		return "", nil
	}
	// The handle belongs to the clipboard: never free it.
	h, _, err := procGetClipboardData.Call(winCFUnicodeText)
	if h == 0 {
		return "", winCallErr("GetClipboardData", err)
	}
	size, _, err := procGlobalSize.Call(h)
	if size == 0 {
		return "", winCallErr("GlobalSize", err)
	}
	ptr, _, err := procGlobalLock.Call(h)
	if ptr == 0 {
		return "", winCallErr("GlobalLock", err)
	}
	n := int(size / 2)
	if n > winClipMaxUnits {
		n = winClipMaxUnits
	}
	// Copy out (decoding stops at the first NUL) before unlocking.
	s := winDecodeUTF16(unsafe.Slice(winPtr[uint16](ptr), n))
	// GlobalUnlock returns 0 both on error and when the lock count drops to
	// zero (the normal case), so its result is not an error signal here.
	_, _, _ = procGlobalUnlock.Call(h)
	return s, nil
}

// SetClipboardText replaces the clipboard with s as CF_UNICODETEXT, turning
// lone "\n" into "\r\n" (Windows line endings).
func (p *winPlatform) SetClipboardText(s string) error {
	u := winEncodeClipboard(s)
	if len(u) > winClipMaxUnits {
		return errors.New("platform: clipboard text too large")
	}
	p.clipMu.Lock()
	defer p.clipMu.Unlock()
	_, err := winClipDo(func(owner uintptr) (string, error) { return "", winWriteClipboard(owner, u) })
	return err
}

func winWriteClipboard(owner uintptr, u []uint16) error {
	bytes := uintptr(len(u)) * 2
	// Allocate and fill the block before opening the clipboard, to hold the
	// global clipboard lock as briefly as possible.
	h, _, err := procGlobalAlloc.Call(winGMEMMoveable, bytes)
	if h == 0 {
		return winCallErr("GlobalAlloc", err)
	}
	owned := true // we must free h unless the clipboard takes it
	defer func() {
		if owned {
			_, _, _ = procGlobalFree.Call(h)
		}
	}()
	ptr, _, err := procGlobalLock.Call(h)
	if ptr == 0 {
		return winCallErr("GlobalLock", err)
	}
	copy(unsafe.Slice(winPtr[uint16](ptr), len(u)), u)
	_, _, _ = procGlobalUnlock.Call(h)

	if err := winOpenClipboard(owner); err != nil {
		return err
	}
	defer winCloseClipboard()
	// EmptyClipboard makes the window passed to OpenClipboard the owner.
	if r, _, err := procEmptyClipboard.Call(); uint32(r) == 0 {
		return winCallErr("EmptyClipboard", err)
	}
	if r, _, err := procSetClipboardData.Call(winCFUnicodeText, h); r == 0 {
		return winCallErr("SetClipboardData", err)
	}
	owned = false // the system owns the memory now
	return nil
}
