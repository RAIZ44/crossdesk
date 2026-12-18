// Package xfer plans and streams bounded file bundles without OS clipboard dependencies.
package xfer

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

type Purpose uint8

const (
	PurposeClipboard Purpose = 1
	PurposeDrag      Purpose = 2
	MaxEntries               = 1_000_000
	MaxManifestBytes         = 64 << 20
	maxPathBytes             = 32 << 10
	maxPathDepth             = 128
)

type Entry struct {
	Path    string
	Dir     bool
	Size    int64
	Mode    uint32
	ModTime int64 // Unix nanoseconds.
}

type Manifest struct {
	ID         uint64
	Purpose    Purpose
	Text, HTML string
	RTF        []byte
	PNGSize    int64
	Entries    []Entry
	TotalBytes int64
}

// Plan walks each selected item in lexical order. Symlinks and special files
// are reported in skipped, including when a selected top-level item is a link.
func Plan(paths []string) (entries []Entry, skipped []string, total int64, err error) {
	names := make(map[string]bool)
	for _, selected := range paths {
		selected = filepath.Clean(selected)
		base := filepath.Base(selected)
		if base == "." || base == string(filepath.Separator) || base == ".." {
			return nil, skipped, 0, fmt.Errorf("xfer: invalid top-level path %q", selected)
		}
		key := fold(base)
		if names[key] {
			return nil, skipped, 0, fmt.Errorf("xfer: duplicate top-level name %q", base)
		}
		names[key] = true
		err = filepath.WalkDir(selected, func(local string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			info, e := d.Info()
			if e != nil {
				return e
			}
			if !info.IsDir() && !info.Mode().IsRegular() {
				skipped = append(skipped, local)
				return nil
			}
			rel, e := filepath.Rel(selected, local)
			if e != nil {
				return e
			}
			name := base
			if rel != "." {
				name += "/" + filepath.ToSlash(rel)
			}
			size := int64(0)
			if !info.IsDir() {
				size = info.Size()
			}
			if size < 0 || total > math.MaxInt64-size || len(entries) == MaxEntries {
				return errors.New("xfer: bundle size or entry limit exceeded")
			}
			total += size
			entries = append(entries, Entry{name, info.IsDir(), size, uint32(info.Mode().Perm()), info.ModTime().UnixNano()})
			return nil
		})
		if err != nil {
			return nil, skipped, 0, fmt.Errorf("xfer: plan %q: %w", selected, err)
		}
	}
	return entries, skipped, total, nil
}

// sanitizePath takes the destination OS explicitly so Windows rules are also
// testable on Unix. Backslashes are inspected as separators for traversal, but
// otherwise remain filename characters (replaced on Windows).
func sanitizePath(name, targetOS string) (string, error) {
	if name == "" || len(name) > maxPathBytes || strings.Count(name, "/") >= maxPathDepth || !utf8.ValidString(name) || strings.HasPrefix(name, "/") || strings.HasPrefix(name, "\\") {
		return "", fmt.Errorf("xfer: invalid relative path %q", name)
	}
	for _, component := range strings.Split(strings.ReplaceAll(name, "\\", "/"), "/") {
		if component == "" || component == "." || component == ".." ||
			(len(component) >= 2 && isLetter(component[0]) && component[1] == ':') {
			return "", fmt.Errorf("xfer: unsafe path %q", name)
		}
	}
	parts := strings.Split(name, "/")
	for i, component := range parts {
		for _, r := range component {
			if unicode.IsControl(r) {
				return "", fmt.Errorf("xfer: control character in path %q", name)
			}
		}
		if targetOS == "windows" {
			component = strings.Map(func(r rune) rune {
				if strings.ContainsRune(`<>:"|?*\`, r) {
					return '_'
				}
				return r
			}, component)
			end := len(strings.TrimRight(component, ". "))
			component = component[:end] + strings.Repeat("_", len(component)-end)
			stem, extension, hasExtension := strings.Cut(component, ".")
			originalStem := stem
			stem = strings.ToUpper(strings.TrimRight(stem, " "))
			reserved := stem == "CON" || stem == "PRN" || stem == "AUX" || stem == "NUL" || stem == "CONIN$" || stem == "CONOUT$"
			if len(stem) == 4 && (strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT")) && stem[3] >= '1' && stem[3] <= '9' {
				reserved = true
			}
			if (strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT")) && strings.Contains("¹²³", strings.TrimPrefix(strings.TrimPrefix(stem, "COM"), "LPT")) && len([]rune(stem)) == 4 {
				reserved = true
			}
			if reserved {
				// A suffix after the extension still leaves CON.txt reserved.
				component = strings.TrimRight(originalStem, " ") + "_"
				if hasExtension {
					component += "." + extension
				}
			}
		}
		parts[i] = component
	}
	return strings.Join(parts, "/"), nil
}

func isLetter(b byte) bool { return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' }

// fold canonicalizes the complete Unicode simple-fold orbit, including final
// sigma and the long s, which strings.ToLower alone does not equate.
func fold(s string) string {
	return strings.Map(func(r rune) rune {
		least := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			if next < least {
				least = next
			}
		}
		return least
	}, s)
}

// validate checks totals before any disk writes, and rejects aliases and file /
// directory conflicts, including implicit ancestors of nested entries.
func validate(m *Manifest, targetOS string) error {
	if m.Purpose != PurposeClipboard && m.Purpose != PurposeDrag {
		return errors.New("xfer: unknown purpose")
	}
	if len(m.Entries) > MaxEntries || m.PNGSize < 0 || m.TotalBytes < 0 {
		return errors.New("xfer: invalid size or entry count")
	}
	if m.Purpose == PurposeDrag && (m.Text != "" || m.HTML != "" || len(m.RTF) != 0 || m.PNGSize != 0) {
		return errors.New("xfer: clipboard formats in drag")
	}
	type node struct {
		name          string
		dir, explicit bool
	}
	seen := make(map[string]node)
	pathBytes := 0
	total := m.PNGSize
	for i := range m.Entries {
		e := &m.Entries[i]
		name, err := sanitizePath(e.Path, targetOS)
		if err != nil {
			return err
		}
		if e.Size < 0 || e.Dir && e.Size != 0 || total > math.MaxInt64-e.Size {
			return errors.New("xfer: invalid entry size")
		}
		total += e.Size
		parts := strings.Split(name, "/")
		for j := range parts {
			prefix := strings.Join(parts[:j+1], "/")
			key := fold(prefix)
			last := j == len(parts)-1
			dir := !last || e.Dir
			old, exists := seen[key]
			if !exists {
				pathBytes += len(prefix)
				if len(seen) == MaxEntries || pathBytes > MaxManifestBytes {
					return errors.New("xfer: expanded path limit exceeded")
				}
			}
			if exists && (old.name != prefix || !old.dir || !dir || last && old.explicit) {
				return fmt.Errorf("xfer: duplicate or conflicting path %q", name)
			}
			seen[key] = node{prefix, dir, last || old.explicit}
		}
		e.Path = name
	}
	if total != m.TotalBytes {
		return errors.New("xfer: manifest total does not match sizes")
	}
	return nil
}

// source opens relative to a selected item's parent. Root prevents an edited
// directory or link from escaping that parent between inspection and open.
func source(name string, paths []string) (*os.File, error) {
	parts := strings.SplitN(name, "/", 2)
	for _, selected := range paths {
		selected = filepath.Clean(selected)
		if filepath.Base(selected) != parts[0] {
			continue
		}
		root, err := os.OpenRoot(filepath.Dir(selected))
		if err != nil {
			return nil, err
		}
		defer root.Close()
		local := filepath.FromSlash(name)
		for at := local; at != "."; at = filepath.Dir(at) {
			info, err := root.Lstat(at)
			if err != nil {
				return nil, err
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return nil, errors.New("xfer: source became a symlink")
			}
		}
		before, err := root.Lstat(local)
		if err != nil {
			return nil, err
		}
		f, err := root.OpenFile(local, os.O_RDONLY|nonblockFlag, 0)
		if err != nil {
			return nil, err
		}
		after, err := f.Stat()
		if err != nil || !after.Mode().IsRegular() || !os.SameFile(before, after) {
			f.Close()
			return nil, errors.New("xfer: source changed or is not a regular file")
		}
		return f, nil
	}
	return nil, fmt.Errorf("xfer: no local path for %q", name)
}
