package xfer

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Prune keeps the newest keep directories and removes expired bundles even
// among those. Protected bundle directories (or paths inside them) always win.
// A nonpositive maxAge disables expiry. Symlinks are never traversed.
func Prune(root string, keep int, maxAge time.Duration, protect ...string) error {
	if keep < 0 {
		return errors.New("xfer: negative prune count")
	}
	items, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	type bundle struct {
		name string
		time time.Time
	}
	var bundles []bundle
	var result error
	for _, item := range items {
		if !item.IsDir() {
			continue
		}
		info, err := item.Info()
		if err != nil {
			result = errors.Join(result, err)
			continue
		}
		bundles = append(bundles, bundle{item.Name(), info.ModTime()})
	}
	sort.Slice(bundles, func(i, j int) bool {
		if bundles[i].time.Equal(bundles[j].time) {
			return bundles[i].name > bundles[j].name
		}
		return bundles[i].time.After(bundles[j].time)
	})
	cutoff := time.Now().Add(-maxAge)
	for i, item := range bundles {
		if i < keep && (maxAge <= 0 || !item.time.Before(cutoff)) {
			continue
		}
		name, err := filepath.Abs(filepath.Join(root, item.name))
		if err != nil {
			result = errors.Join(result, err)
			continue
		}
		protected := false
		for _, p := range protect {
			if p == "" {
				continue
			}
			p, err = filepath.Abs(p)
			if err != nil {
				result = errors.Join(result, err)
				protected = true
				break
			}
			if inside(name, p) || inside(p, name) {
				protected = true
				break
			}
		}
		if !protected {
			result = errors.Join(result, removeBundle(name))
		}
	}
	return result
}

// Received directories can be read-only or lack search permission. Restore
// owner access before deletion. WalkDir does not descend through symlinks.
func removeBundle(name string) error { return RemoveBundle(name) }

// RemoveBundle restores owner access and removes a received bundle. All
// traversal and chmod operations use opened roots: WalkDir's no-symlink rule
// alone does not prevent a directory being replaced after its inspection.
func RemoveBundle(name string) error {
	parent, err := os.OpenRoot(filepath.Dir(name))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer parent.Close()
	return removeBundleInRoot(parent, filepath.Base(name))
}

func removeBundleInRoot(parent *os.Root, base string) error {
	before, err := parent.Lstat(base)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !before.IsDir() {
		return parent.Remove(base)
	}
	root, err := parent.OpenRoot(base)
	if err != nil {
		return err
	}
	defer root.Close()
	after, err := root.Stat(".")
	if err != nil || !os.SameFile(before, after) {
		return errors.New("xfer: bundle changed during cleanup")
	}
	_ = fs.WalkDir(root.FS(), ".", func(local string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return root.Chmod(local, 0o700)
		}
		if entry.Type().IsRegular() {
			return root.Chmod(local, 0o600)
		}
		return nil
	})
	return parent.RemoveAll(base)
}

func inside(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
