//go:build windows

package platform

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"unsafe"
)

const (
	winCFDIB   = 8
	winCFHDROP = 15
	winCFDIBV5 = 17
)

var (
	procGetClipboardSequenceNumber = winUser32.NewProc("GetClipboardSequenceNumber")
	procRegisterClipboardFormatW   = winUser32.NewProc("RegisterClipboardFormatW")
	winFormats                     struct {
		sync.Once
		html, rtf, png, effect uint32
		err                    error
	}
)

func winClipboardFormats() error {
	winFormats.Do(func() {
		if err := procRegisterClipboardFormatW.Find(); err != nil {
			winFormats.err = err
			return
		}
		for _, f := range []struct {
			name string
			id   *uint32
		}{
			{"HTML Format", &winFormats.html}, {"Rich Text Format", &winFormats.rtf},
			{"PNG", &winFormats.png}, {"Preferred DropEffect", &winFormats.effect},
		} {
			name := syscall.StringToUTF16Ptr(f.name)
			r, _, err := procRegisterClipboardFormatW.Call(uintptr(unsafe.Pointer(name)))
			if uint32(r) == 0 {
				winFormats.err = winCallErr("RegisterClipboardFormatW("+f.name+")", err)
				return
			}
			*f.id = uint32(r)
		}
	})
	return winFormats.err
}

func (p *winPlatform) ClipboardSeq() uint64 {
	r, _, _ := procGetClipboardSequenceNumber.Call()
	return uint64(uint32(r))
}

// winReadGlobal copies while locked. The caller never owns a handle obtained
// from GetClipboardData, nor an HGLOBAL inside an IDataObject STGMEDIUM.
func winReadGlobal(h uintptr) ([]byte, error) {
	size, _, err := procGlobalSize.Call(h)
	if size == 0 || size > winClipMaxBytes {
		return nil, winCallErr("GlobalSize (empty or excessive clipboard)", err)
	}
	ptr, _, err := procGlobalLock.Call(h)
	if ptr == 0 {
		return nil, winCallErr("GlobalLock", err)
	}
	defer procGlobalUnlock.Call(h)
	return bytes.Clone(unsafe.Slice(winPtr[byte](ptr), int(size))), nil
}

func winAllocGlobal(b []byte) (uintptr, error) {
	if len(b) == 0 || len(b) > winClipMaxBytes {
		return 0, errors.New("platform: invalid clipboard allocation size")
	}
	// GlobalSize can exceed the requested size. Zero padding as well so
	// binary clipboard readers cannot observe uninitialized allocator bytes.
	h, _, err := procGlobalAlloc.Call(winGMEMMoveable|winGMEMZeroInit, uintptr(len(b)))
	if h == 0 {
		return 0, winCallErr("GlobalAlloc", err)
	}
	ptr, _, err := procGlobalLock.Call(h)
	if ptr == 0 {
		procGlobalFree.Call(h)
		return 0, winCallErr("GlobalLock", err)
	}
	copy(unsafe.Slice(winPtr[byte](ptr), len(b)), b)
	procGlobalUnlock.Call(h)
	return h, nil
}

func winClipboardBytes(format uint32) ([]byte, error) {
	available, _, _ := procIsClipboardFormatAvailable.Call(uintptr(format))
	if uint32(available) == 0 {
		return nil, nil
	}
	h, _, err := procGetClipboardData.Call(uintptr(format))
	if h == 0 {
		return nil, winCallErr("GetClipboardData", err)
	}
	return winReadGlobal(h)
}

func winQueryFiles(h uintptr) ([]string, error) {
	if err := winShellInit(); err != nil {
		return nil, err
	}
	// Validate the allocation size before asking shell32 to enumerate it.
	b, err := winReadGlobal(h)
	if err != nil {
		return nil, err
	}
	count, _, err := winValidateDropFiles(b)
	if err != nil {
		return nil, err
	}
	n, _, _ := winShell.dragQueryFile.Call(h, 0xffffffff, 0, 0)
	if uint32(n) != count {
		return nil, errors.New("platform: DragQueryFileW count disagrees with DROPFILES")
	}
	paths := make([]string, 0, min(int(uint32(n)), 1024))
	var total uint64
	for i := uint32(0); i < uint32(n); i++ {
		r, _, _ := winShell.dragQueryFile.Call(h, uintptr(i), 0, 0)
		length := uint32(r) // UINT, not SIZE_T
		if length == 0 || length > 32767 {
			return nil, errors.New("platform: invalid HDROP path length")
		}
		total += uint64(length+1) * 2
		if total > winClipMaxBytes {
			return nil, errors.New("platform: HDROP paths too large")
		}
		buf := make([]uint16, int(length)+1)
		got, _, _ := winShell.dragQueryFile.Call(h, uintptr(i), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		if uint32(got) != uint32(length) {
			return nil, errors.New("platform: DragQueryFileW path changed")
		}
		path := syscall.UTF16ToString(buf)
		if !filepath.IsAbs(path) {
			return nil, errors.New("platform: HDROP contains a relative path")
		}
		paths = append(paths, path)
	}
	// Do not call DragFinish: clipboard/ReleaseStgMedium owns this HDROP.
	return paths, nil
}

func (p *winPlatform) ReadClipboard() (ClipData, error) {
	if err := winClipboardFormats(); err != nil {
		return ClipData{}, err
	}
	p.clipMu.Lock()
	defer p.clipMu.Unlock()
	return winClipValue(func(owner uintptr) (ClipData, error) {
		var c ClipData
		if err := winOpenClipboard(owner); err != nil {
			return c, err
		}
		defer winCloseClipboard()
		var errs []error
		read := func(format uint32) []byte {
			b, err := winClipboardBytes(format)
			if err != nil {
				errs = append(errs, fmt.Errorf("clipboard format %d: %w", format, err))
			}
			return b
		}
		if b := read(winCFUnicodeText); len(b) != 0 {
			if len(b)%2 != 0 {
				errs = append(errs, errors.New("platform: odd UTF-16 clipboard size"))
			} else {
				u := make([]uint16, len(b)/2)
				for i := range u {
					u[i] = binary.LittleEndian.Uint16(b[2*i:])
				}
				c.Text = winDecodeUTF16(u)
			}
		}
		if b := read(winFormats.html); len(b) != 0 {
			var err error
			c.HTML, err = winParseCFHTML(b)
			if err != nil {
				errs = append(errs, err)
			}
		}
		if b := read(winFormats.rtf); len(b) != 0 {
			if end := bytes.IndexByte(b, 0); end >= 0 {
				b = b[:end]
			}
			c.RTF = b
		}
		c.PNG = read(winFormats.png)
		if len(c.PNG) == 0 {
			for _, format := range []uint32{winCFDIBV5, winCFDIB} {
				if b := read(format); len(b) != 0 {
					var err error
					c.PNG, err = winDIBToPNG(b)
					if err != nil {
						errs = append(errs, err)
					} else {
						break
					}
				}
			}
		}
		if available, _, _ := procIsClipboardFormatAvailable.Call(winCFHDROP); uint32(available) != 0 {
			h, _, err := procGetClipboardData.Call(winCFHDROP)
			if h == 0 {
				errs = append(errs, winCallErr("GetClipboardData(CF_HDROP)", err))
			} else {
				c.Files, err = winQueryFiles(h)
				if err != nil {
					errs = append(errs, err)
				}
			}
		}
		return c, errors.Join(errs...)
	})
}

func winExistingPaths(paths []string) ([]string, error) {
	if len(paths) > 1<<20 {
		return nil, errors.New("platform: too many paths")
	}
	out := make([]string, len(paths))
	for i, path := range paths {
		if !filepath.IsAbs(path) {
			return nil, fmt.Errorf("platform: path is not absolute: %q", path)
		}
		if _, err := syscall.UTF16FromString(path); err != nil {
			return nil, err
		}
		if _, err := os.Stat(path); err != nil {
			return nil, err
		}
		out[i] = filepath.Clean(path)
	}
	return out, nil
}

func (p *winPlatform) WriteClipboard(c ClipData) error {
	if err := winClipboardFormats(); err != nil {
		return err
	}
	type formatData struct {
		format uint32
		data   []byte
		handle uintptr
	}
	var formats []formatData
	add := func(format uint32, b []byte) { formats = append(formats, formatData{format: format, data: b}) }
	if c.Text != "" {
		u := winEncodeClipboard(c.Text)
		if len(u) > winClipMaxUnits {
			return errors.New("platform: clipboard text too large")
		}
		b := make([]byte, 2*len(u))
		for i, v := range u {
			binary.LittleEndian.PutUint16(b[2*i:], v)
		}
		add(winCFUnicodeText, b)
	}
	if c.HTML != "" {
		b, err := winWrapCFHTML(c.HTML)
		if err != nil {
			return err
		}
		add(winFormats.html, b)
	}
	if len(c.RTF) != 0 {
		if len(c.RTF) >= winClipMaxBytes {
			return errors.New("platform: RTF clipboard too large")
		}
		add(winFormats.rtf, append(bytes.Clone(c.RTF), 0))
	}
	if len(c.PNG) != 0 {
		dib, err := winPNGToDIB(c.PNG)
		if err != nil {
			return err
		}
		add(winFormats.png, bytes.Clone(c.PNG))
		add(winCFDIB, dib)
	}
	if len(c.Files) != 0 {
		paths, err := winExistingPaths(c.Files)
		if err != nil {
			return err
		}
		b, err := winEncodeDropFiles(paths)
		if err != nil {
			return err
		}
		add(winCFHDROP, b)
		add(winFormats.effect, []byte{1, 0, 0, 0}) // DWORD DROPEFFECT_COPY
	}
	// Prepare every allocation before EmptyClipboard. Failed conversions or
	// allocations leave the old clipboard intact. SetClipboardData itself
	// is not transactional: report a partial write if Windows rejects a format.
	for i := range formats {
		h, err := winAllocGlobal(formats[i].data)
		if err != nil {
			for _, f := range formats[:i] {
				procGlobalFree.Call(f.handle)
			}
			return err
		}
		formats[i].handle = h
		formats[i].data = nil
	}
	p.clipMu.Lock()
	defer p.clipMu.Unlock()
	_, err := winClipDo(func(owner uintptr) (string, error) {
		// This closure owns the handles even if the caller times out.
		defer func() {
			for _, f := range formats {
				if f.handle != 0 {
					procGlobalFree.Call(f.handle)
				}
			}
		}()
		if owner == 0 {
			return "", errors.New("platform: clipboard owner window unavailable")
		}
		if err := winOpenClipboard(owner); err != nil {
			return "", err
		}
		defer winCloseClipboard()
		if r, _, err := procEmptyClipboard.Call(); uint32(r) == 0 {
			return "", winCallErr("EmptyClipboard", err)
		}
		var errs []error
		for i := range formats {
			f := &formats[i]
			if r, _, err := procSetClipboardData.Call(uintptr(f.format), f.handle); r == 0 {
				errs = append(errs, winCallErr("SetClipboardData", err))
			} else {
				f.handle = 0
			} // ownership transferred to the system
		}
		return "", errors.Join(errs...)
	})
	return err
}
