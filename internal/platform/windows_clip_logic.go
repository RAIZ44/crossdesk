package platform

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// Bound allocations before decoding OS-owned clipboard data or PNG dimensions.
const winClipMaxBytes = 256 << 20

func winWrapCFHTML(fragment string) ([]byte, error) {
	if len(fragment) > winClipMaxBytes-256 {
		return nil, errors.New("platform: HTML clipboard too large")
	}
	if !utf8.ValidString(fragment) || strings.ContainsRune(fragment, 0) {
		return nil, errors.New("platform: invalid UTF-8 HTML fragment")
	}
	const header = "Version:1.0\r\nStartHTML:%010d\r\nEndHTML:%010d\r\nStartFragment:%010d\r\nEndFragment:%010d\r\n"
	const prefix = "<html><body><!--StartFragment-->"
	const suffix = "<!--EndFragment--></body></html>"
	start := len(fmt.Sprintf(header, 0, 0, 0, 0))
	end := start + len(prefix) + len(fragment) + len(suffix)
	if end >= winClipMaxBytes {
		return nil, errors.New("platform: HTML clipboard too large")
	}
	b := []byte(fmt.Sprintf(header, start, end, start+len(prefix), start+len(prefix)+len(fragment)))
	b = append(b, prefix...)
	b = append(b, fragment...)
	b = append(b, suffix...)
	return append(b, 0), nil // terminating NUL is outside every offset
}

func winParseCFHTML(b []byte) (string, error) {
	// Header values are byte offsets, not rune counts. Only scan header lines,
	// so a fragment containing a forged field cannot replace a real offset.
	values := make(map[string]int64)
	pos := 0
	headerLimit := min(len(b), 64<<10)
	for pos < headerLimit {
		// A context-free fragment can itself contain colon/newline pairs.
		// Stop at its known byte offset before interpreting any content.
		if start, ok := values["StartFragment"]; ok && start >= 0 && int64(pos) >= start {
			break
		}
		n := bytes.IndexAny(b[pos:headerLimit], "\r\n")
		if n < 0 {
			break
		}
		line := strings.TrimSpace(string(b[pos : pos+n]))
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			break
		}
		switch key {
		case "StartHTML", "EndHTML", "StartFragment", "EndFragment":
			if _, exists := values[key]; exists {
				return "", errors.New("platform: duplicate CF_HTML offset")
			}
			v, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
			if err != nil {
				return "", errors.New("platform: invalid CF_HTML offset")
			}
			values[key] = v
		}
		pos += n + 1
		if b[pos-1] == '\r' && pos < len(b) && b[pos] == '\n' {
			pos++
		}
		if start, ok := values["StartHTML"]; ok && start >= 0 && int64(pos) >= start {
			break
		}
	}
	start, a := values["StartFragment"]
	end, z := values["EndFragment"]
	if !a || !z || start < int64(pos) || end < start || end > int64(len(b)) {
		return "", errors.New("platform: invalid CF_HTML fragment bounds")
	}
	if h, ok := values["StartHTML"]; ok && h != -1 && (h < int64(pos) || h > start) {
		return "", errors.New("platform: invalid CF_HTML HTML start")
	}
	if h, ok := values["EndHTML"]; ok && h != -1 && (h < end || h > int64(len(b))) {
		return "", errors.New("platform: invalid CF_HTML HTML end")
	}
	fragment := b[start:end]
	if !utf8.Valid(fragment) || bytes.IndexByte(fragment, 0) >= 0 {
		return "", errors.New("platform: invalid CF_HTML UTF-8")
	}
	return string(fragment), nil
}

func winEncodeDropFiles(paths []string) ([]byte, error) {
	if len(paths) > 1<<20 {
		return nil, errors.New("platform: excessive DROPFILES count")
	}
	// DROPFILES has five DWORD-sized fields, including BOOL fNC and fWide.
	b := make([]byte, 20)
	binary.LittleEndian.PutUint32(b, 20)
	binary.LittleEndian.PutUint32(b[16:], 1)
	for _, path := range paths {
		if path == "" || strings.ContainsRune(path, 0) || !utf8.ValidString(path) {
			return nil, errors.New("platform: invalid DROPFILES path")
		}
		u := utf16.Encode([]rune(path))
		if len(u) > 32767 || len(b)+2*len(u)+4 > winClipMaxBytes {
			return nil, errors.New("platform: DROPFILES list too large")
		}
		for _, v := range u {
			b = binary.LittleEndian.AppendUint16(b, v)
		}
		b = append(b, 0, 0)
	}
	if len(paths) == 0 {
		b = append(b, 0, 0)
	}
	return append(b, 0, 0), nil
}

func winDecodeDropFiles(b []byte) ([]string, error) {
	bad := errors.New("platform: invalid Unicode DROPFILES")
	_, wide, err := winValidateDropFiles(b)
	if err != nil {
		return nil, err
	}
	if !wide {
		return nil, bad
	}
	off := binary.LittleEndian.Uint32(b)
	var paths []string
	var u []uint16
	for i := int(off); i+1 < len(b); i += 2 {
		v := binary.LittleEndian.Uint16(b[i:])
		if v == 0 {
			if len(u) == 0 {
				if len(paths) == 0 && binary.LittleEndian.Uint16(b[i+2:]) != 0 {
					return nil, bad
				}
				return paths, nil
			}
			paths = append(paths, string(utf16.Decode(u)))
			u = u[:0]
		} else {
			u = append(u, v)
			if len(u) > 32767 {
				return nil, bad
			}
		}
	}
	return nil, bad // list must have a second NUL
}

// Validate before DragQueryFileW: malformed pFiles or a missing terminator
// must never cause shell32 to walk beyond an untrusted HGLOBAL allocation.
// ANSI lists are validated as bytes; shell32 applies the system code page.
func winValidateDropFiles(b []byte) (uint32, bool, error) {
	bad := errors.New("platform: invalid DROPFILES allocation")
	if len(b) < 22 || len(b) > winClipMaxBytes {
		return 0, false, bad
	}
	wide := binary.LittleEndian.Uint32(b[16:]) != 0
	width := 1
	if wide {
		width = 2
	}
	off64 := uint64(binary.LittleEndian.Uint32(b))
	if off64 < 20 || off64 > uint64(len(b)-2*width) || (wide && off64%2 != 0) {
		return 0, wide, bad
	}
	off := int(off64)
	unit := func(i int) uint16 {
		if wide {
			return binary.LittleEndian.Uint16(b[i:])
		}
		return uint16(b[i])
	}
	var count uint32
	start := off
	for i := off; i+width <= len(b); i += width {
		v := unit(i)
		if v == 0 {
			if i == start {
				if count == 0 && unit(i+width) != 0 {
					return 0, wide, bad
				}
				return count, wide, nil
			}
			count++
			if count > 1<<20 {
				return 0, wide, bad
			}
			start = i + width
		} else if i-start >= 32767*width {
			return 0, wide, bad
		}
	}
	return 0, wide, bad
}
