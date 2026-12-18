package xfer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

func TestManifestDecoderRejectsBombBeforeRemainder(t *testing.T) {
	// An invalid third object proves the cap is enforced before decoding it,
	// rather than after allocating the entire hostile array.
	d := json.NewDecoder(strings.NewReader(`[{}, {}, {invalid`))
	if _, err := decodeEntries(d, 2); err == nil || !strings.Contains(err.Error(), "entry count") {
		t.Fatalf("did not stop decoding at cap: %v", err)
	}
	for _, data := range []string{`null`, `[]`, `{"Entries":[],"Entries":[]}`, `{"Purpose":1} {}`, `{"Entries":{}}`, `{"Unknown":[]}`} {
		if _, err := decodeManifest([]byte(data)); err == nil {
			t.Fatalf("accepted malformed/ambiguous manifest %s", data)
		}
	}
}

func TestReceiveRejectsParentReplacedBySymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires symlink privilege")
	}
	outside := t.TempDir()
	file := filepath.Join(outside, "file")
	if err := os.WriteFile(file, []byte("safe"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := fileManifest("folder/file", 2)
	root := t.TempDir()
	_, err := Receive(context.Background(), bytes.NewReader(rawBundle(t, m, []byte("ab"))), ReceiveOptions{
		Root: root, MaxBytes: 10, OnManifest: func(_ Manifest, top []string) {
			if err := os.RemoveAll(top[0]); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, top[0]); err != nil {
				t.Fatal(err)
			}
		},
	})
	if err == nil {
		t.Fatal("accepted a replaced parent directory")
	}
	if got, err := os.ReadFile(file); err != nil || string(got) != "safe" {
		t.Fatalf("outside file changed: %q %v", got, err)
	}
	assertEmpty(t, root)
}

func TestCleanupDoesNotFollowSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires symlink privilege")
	}
	outside := t.TempDir()
	file := filepath.Join(outside, "file")
	if err := os.WriteFile(file, []byte("safe"), 0o400); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	dir := filepath.Join(root, "bundle")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "outside")); err != nil {
		t.Fatal(err)
	}
	if err := RemoveBundle(dir); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0o400 {
		t.Fatalf("cleanup touched external permissions: %v %v", info, err)
	}
	if err := os.Symlink(outside, dir); err != nil {
		t.Fatal(err)
	}
	if err := RemoveBundle(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("cleanup followed bundle symlink: %v", err)
	}
}

type fullWriter struct{}

func (fullWriter) Write([]byte) (int, error) { return 0, syscall.ENOSPC }

func TestProgressWriterPreservesDiskWriteFailure(t *testing.T) {
	var done int64
	w := progressWriter{w: fullWriter{}, done: &done, total: 4}
	if err := writeAll(w, []byte("data")); !errors.Is(err, syscall.ENOSPC) || done != 0 {
		t.Fatalf("disk write failure lost: done=%d err=%v", done, err)
	}
}
