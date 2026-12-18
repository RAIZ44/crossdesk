//go:build darwin

package platform

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// NUL separators preserve names containing newlines, tabs, and URL syntax.
// Absolute UTF-8 paths are required by NSURL's file URL pasteboard writer.
func darwinEncodePaths(paths []string) ([]byte, error) {
	var out []byte
	for _, path := range paths {
		if !filepath.IsAbs(path) || strings.ContainsRune(path, 0) || !utf8.ValidString(path) {
			return nil, fmt.Errorf("platform: invalid absolute file path %q", path)
		}
		if _, err := os.Stat(path); err != nil {
			return nil, fmt.Errorf("platform: file path %q: %w", path, err)
		}
		out = append(out, path...)
		out = append(out, 0)
	}
	return out, nil
}

func darwinDecodePaths(data []byte) ([]string, error) {
	var paths []string
	for len(data) > 0 {
		n := bytes.IndexByte(data, 0)
		if n <= 0 || !utf8.Valid(data[:n]) || !filepath.IsAbs(string(data[:n])) {
			return nil, fmt.Errorf("platform: invalid pasteboard file paths")
		}
		paths = append(paths, string(data[:n]))
		data = data[n+1:]
	}
	return paths, nil
}

type darwinDragSnapshot struct {
	seq   uint64
	paths []string
}

func darwinNormalizeText(s string) string {
	return strings.ToValidUTF8(strings.ReplaceAll(s, "\r\n", "\n"), "�")
}

// Each physical press gets its own baseline. An old drag pasteboard must
// never turn an ordinary click into a file drag on the next press.
func darwinObservedFiles(press, current *darwinDragSnapshot) ([]string, bool) {
	if press == nil || current == nil || current.seq <= press.seq || len(current.paths) == 0 {
		return nil, false
	}
	return append([]string(nil), current.paths...), true
}
