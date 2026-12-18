package xfer

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func rawBundle(t *testing.T, m Manifest, data []byte) []byte {
	t.Helper()
	manifest, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	b := append([]byte("MSXF"), wireVersion)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(manifest)))
	b = append(b, manifest...)
	b = append(b, data...)
	b = append(b, "DONE"...)
	return binary.LittleEndian.AppendUint64(b, uint64(m.TotalBytes))
}

func fileManifest(name string, size int64) Manifest {
	return Manifest{ID: 7, Purpose: PurposeClipboard, Entries: []Entry{{Path: name, Size: size, Mode: 0o644, ModTime: time.Now().UnixNano()}}, TotalBytes: size}
}

func assertEmpty(t *testing.T, root string) {
	t.Helper()
	items, err := os.ReadDir(root)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(items) != 0 {
		t.Fatalf("bundle not cleaned up: %v", items)
	}
}

func TestSanitizePaths(t *testing.T) {
	bad := []string{"", ".", "..", "../escape", "a/../b", "/abs", "//host/share", "C:/bad", "C:bad", "a/C:bad", `C:\bad`, `..\escape`, `a\..\escape`, `\abs`, `\\host\share`, "a//b", "a/", "a/./b", "a/\x00b", "a/\nb", "a/\x7fb", "a/\u0085b", `a/..\b`, `a\./b`, "bad\xff"}
	for _, target := range []string{"darwin", "windows"} {
		for _, name := range bad {
			t.Run(target+fmt.Sprintf("/%q", name), func(t *testing.T) {
				if clean, err := sanitizePath(name, target); err == nil {
					t.Fatalf("accepted %q as %q", name, clean)
				}
			})
		}
	}
	cases := map[string]string{
		`a<>:"|?*\b`: "a________b", "CON": "CON_", "con.txt": "con_.txt", "CON .txt": "CON_.txt", "PRN": "PRN_", "aux": "aux_", "NUL": "NUL_", "COM1": "COM1_", "COM9.txt": "COM9_.txt", "COM¹.txt": "COM¹_.txt", "LPT1": "LPT1_", "LPT9": "LPT9_", "name. ": "name__", "COM0": "COM0", "LPT10": "LPT10", "folder/ok.txt": "folder/ok.txt",
	}
	for in, want := range cases {
		got, err := sanitizePath(in, "windows")
		if err != nil || got != want {
			t.Errorf("sanitize %q = %q, %v; want %q", in, got, err, want)
		}
	}
	if got, err := sanitizePath(`a?b\c`, "darwin"); err != nil || got != `a?b\c` {
		t.Fatalf("Unix filename changed: %q %v", got, err)
	}
}

func TestDuplicateAndConflictingPaths(t *testing.T) {
	for _, names := range [][]string{{"a", "A"}, {"a?", "a*"}, {"CON", "CON_"}, {"con.txt", "CON_.TXT"}, {"σ", "ς"}, {"s", "ſ"}, {"a", "a/b"}, {"a/b", "a"}, {"a/b", "A/c"}, {"dir/file", "dir/file"}} {
		m := Manifest{Purpose: PurposeClipboard}
		for _, name := range names {
			m.Entries = append(m.Entries, Entry{Path: name})
		}
		if err := validate(&m, "windows"); err == nil {
			t.Errorf("accepted conflict %v", names)
		}
	}
	for _, entries := range [][]Entry{
		{{Path: "dir", Dir: true}, {Path: "dir/file"}},
		{{Path: "dir/file"}, {Path: "dir", Dir: true}},
	} {
		m := Manifest{Purpose: PurposeClipboard, Entries: entries}
		if err := validate(&m, "windows"); err != nil {
			t.Errorf("valid ancestor rejected: %v", err)
		}
	}
}

func TestPlanAndRoundTrip(t *testing.T) {
	sourceDir := t.TempDir()
	folder := filepath.Join(sourceDir, "folder")
	if err := os.MkdirAll(filepath.Join(folder, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	content := bytes.Repeat([]byte("payload"), 30000)
	file := filepath.Join(folder, "sub", "file")
	if err := os.WriteFile(file, content, 0o751); err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(file, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	paths := []string{folder}
	entries, skipped, total, err := Plan(paths)
	if err != nil || len(skipped) != 0 || total != int64(len(content)) || len(entries) != 3 {
		t.Fatalf("Plan: %v %v %d %v", entries, skipped, total, err)
	}
	png := []byte("image")
	m := Manifest{ID: 12, Purpose: PurposeClipboard, Text: "text", HTML: "<b>text</b>", RTF: []byte("rtf"), PNGSize: int64(len(png)), Entries: entries, TotalBytes: total + int64(len(png))}
	var wire bytes.Buffer
	var sent int64
	if err := Send(context.Background(), &wire, m, png, paths, func(done, total int64) { sent = done }); err != nil {
		t.Fatal(err)
	}
	if sent != m.TotalBytes || string(wire.Bytes()[:5]) != "MSXF\x01" {
		t.Fatalf("bad wire or progress %d", sent)
	}
	var ready bool
	var received int64
	result, err := Receive(context.Background(), &wire, ReceiveOptions{Root: t.TempDir(), MaxBytes: m.TotalBytes, OnManifest: func(m Manifest, top []string) {
		ready = true
		if len(top) != 1 {
			t.Errorf("top levels: %v", top)
			return
		}
		info, err := os.Stat(filepath.Join(top[0], "sub", "file"))
		if err != nil || info.Size() != 0 {
			t.Errorf("placeholder not empty: %v %v", info, err)
		}
		m.Entries[2].Path = "../mutated"
		top[0] = "mutated"
	}, Progress: func(done, total int64) { received = done }})
	if err != nil {
		t.Fatal(err)
	}
	if !ready || received != m.TotalBytes || !bytes.Equal(result.PNG, png) || result.Manifest.Text != m.Text {
		t.Fatalf("bad receive: %+v", result)
	}
	got, err := os.ReadFile(filepath.Join(result.TopLevel[0], "sub", "file"))
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("content mismatch %v", err)
	}
	info, err := os.Stat(filepath.Join(result.TopLevel[0], "sub", "file"))
	if err != nil || !info.ModTime().Equal(stamp) {
		t.Fatalf("mtime: %v %v", info, err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o751 {
		t.Fatalf("mode = %v", info.Mode())
	}
}

func TestReceiveRejectsAndCleansUp(t *testing.T) {
	tests := []struct {
		name   string
		modify func(*Manifest)
		data   []byte
		max    int64
	}{
		{"max bytes", nil, []byte("ab"), 1},
		{"short", nil, []byte("a"), 2},
		{"long", nil, []byte("abc"), 2},
		{"negative file", func(m *Manifest) { m.Entries[0].Size = -1 }, nil, 10},
		{"negative PNG", func(m *Manifest) { m.PNGSize = -1 }, nil, 10},
		{"negative total", func(m *Manifest) { m.TotalBytes = -1 }, nil, 10},
		{"total mismatch", func(m *Manifest) { m.TotalBytes = 3 }, []byte("ab"), 10},
		{"directory size", func(m *Manifest) { m.Entries[0].Dir = true }, []byte("ab"), 10},
		{"purpose", func(m *Manifest) { m.Purpose = 99 }, []byte("ab"), 10},
		{"formats in drag", func(m *Manifest) { m.Purpose = PurposeDrag; m.Text = "bad" }, []byte("ab"), 10},
		{"traversal", func(m *Manifest) { m.Entries[0].Path = "../escape" }, []byte("ab"), 10},
		{"absolute", func(m *Manifest) { m.Entries[0].Path = "/escape" }, []byte("ab"), 10},
		{"drive", func(m *Manifest) { m.Entries[0].Path = `C:\escape` }, []byte("ab"), 10},
		{"backslash", func(m *Manifest) { m.Entries[0].Path = `..\escape` }, []byte("ab"), 10},
		{"duplicate", func(m *Manifest) { m.Entries = append(m.Entries, Entry{Path: "FILE"}) }, []byte("ab"), 10},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			m := fileManifest("file", 2)
			if test.modify != nil {
				test.modify(&m)
			}
			root := t.TempDir()
			if _, err := Receive(context.Background(), bytes.NewReader(rawBundle(t, m, test.data)), ReceiveOptions{Root: root, MaxBytes: test.max}); err == nil {
				t.Fatal("accepted invalid bundle")
			}
			assertEmpty(t, root)
		})
	}
	for _, alter := range []func([]byte) []byte{
		func(b []byte) []byte { return append(b, 'x') },
		func(b []byte) []byte { b[len(b)-1] ^= 1; return b },
		func(b []byte) []byte { b[len(b)-12] = 'X'; return b },
		func(b []byte) []byte { return b[:len(b)-1] },
		func(b []byte) []byte { b[4] = 99; return b },
	} {
		root := t.TempDir()
		if _, err := Receive(context.Background(), bytes.NewReader(alter(rawBundle(t, fileManifest("file", 2), []byte("ab")))), ReceiveOptions{Root: root, MaxBytes: 10}); err == nil {
			t.Fatal("accepted bad trailer/header")
		}
		assertEmpty(t, root)
	}
}

func TestManifestCaps(t *testing.T) {
	root := t.TempDir()
	largeHeader := binary.LittleEndian.AppendUint32([]byte("MSXF\x01"), MaxManifestBytes+1)
	if _, err := Receive(context.Background(), bytes.NewReader(largeHeader), ReceiveOptions{Root: root, MaxBytes: 10}); err == nil {
		t.Fatal("accepted oversized manifest")
	}
	// A compact hostile JSON array exceeds the entry cap without exceeding
	// the manifest byte cap. Validation must precede placeholder creation.
	manifest := `{"Purpose":1,"Entries":[` + strings.Repeat(`{},`, MaxEntries) + `{}` + `]}`
	b := binary.LittleEndian.AppendUint32([]byte("MSXF\x01"), uint32(len(manifest)))
	b = append(b, manifest...)
	if _, err := Receive(context.Background(), bytes.NewReader(b), ReceiveOptions{Root: root, MaxBytes: 10}); err == nil || !strings.Contains(err.Error(), "entry count") {
		t.Fatalf("entry cap: %v", err)
	}
	assertEmpty(t, root)
}

func TestSymlinksSkippedAndPlaceholderCannotEscape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink privilege is not guaranteed")
	}
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("safe"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, skipped, total, err := Plan([]string{dir})
	if err != nil || len(entries) != 2 || len(skipped) != 1 || total != 2 {
		t.Fatalf("Plan followed symlink: %v %v %d %v", entries, skipped, total, err)
	}
	entries, skipped, total, err = Plan([]string{filepath.Join(dir, "link")})
	if err != nil || len(entries) != 0 || len(skipped) != 1 || total != 0 {
		t.Fatalf("Plan followed top-level link: %v %v", entries, err)
	}
	root := t.TempDir()
	_, err = Receive(context.Background(), bytes.NewReader(rawBundle(t, fileManifest("file", 2), []byte("ab"))), ReceiveOptions{Root: root, MaxBytes: 10, OnManifest: func(_ Manifest, top []string) {
		if e := os.Remove(top[0]); e != nil {
			t.Error(e)
		}
		if e := os.Symlink(outside, top[0]); e != nil {
			t.Error(e)
		}
	}})
	if err == nil {
		t.Fatal("wrote through symlink")
	}
	got, _ := os.ReadFile(outside)
	if string(got) != "safe" {
		t.Fatal("modified outside file")
	}
	assertEmpty(t, root)
	// A wire mode carrying symlink/setuid bits still produces an ordinary
	// file with only permission bits. The protocol has no symlink entry type.
	m := fileManifest("file", 2)
	m.Entries[0].Mode = uint32(os.ModeSymlink|os.ModeSetuid|os.ModeSetgid|os.ModeSticky) | 0o100777
	result, err := Receive(context.Background(), bytes.NewReader(rawBundle(t, m, []byte("ab"))), ReceiveOptions{Root: root, MaxBytes: 10})
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(result.TopLevel[0])
	if err != nil || !info.Mode().IsRegular() || info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 || info.Mode().Perm() != 0o777 {
		t.Fatalf("unsafe mode: %v %v", info, err)
	}
}

func TestSendSizeChangesAndErrors(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	for _, size := range []int{1, 3} {
		if err := os.WriteFile(file, bytes.Repeat([]byte{'a'}, size), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := Send(context.Background(), io.Discard, fileManifest("file", 2), nil, []string{file}, nil); err == nil {
			t.Fatal("sent changed size")
		}
	}
	if err := os.WriteFile(file, []byte("ab"), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, _, total, err := Plan([]string{file})
	if err != nil {
		t.Fatal(err)
	}
	m := Manifest{Purpose: PurposeClipboard, Entries: entries, TotalBytes: total}
	if err := Send(context.Background(), io.Discard, m, nil, []string{file}, func(done, total int64) {
		if done == total {
			if err := os.WriteFile(file, []byte("abcd"), 0o600); err != nil {
				t.Error(err)
			}
		}
	}); err == nil {
		t.Fatal("accepted file growing during send")
	}
	if err := Send(context.Background(), zeroWriter{}, Manifest{Purpose: PurposeClipboard}, nil, nil, nil); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short writer: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Send(ctx, io.Discard, m, nil, []string{file}, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
}

type zeroWriter struct{}

func (zeroWriter) Write([]byte) (int, error) { return 0, nil }

func TestReceiveCancellation(t *testing.T) {
	root := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	r, w := io.Pipe()
	done := make(chan error, 1)
	go func() { _, err := Receive(ctx, r, ReceiveOptions{Root: root, MaxBytes: 10}); done <- err }()
	wire := rawBundle(t, fileManifest("file", 2), nil)
	if _, err := w.Write(wire[:len(wire)-12]); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancel succeeded")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancel blocked")
	}
	w.Close()
	assertEmpty(t, root)
}

func TestUnorderedReadOnlyDirectoriesAndPrune(t *testing.T) {
	root := t.TempDir()
	m := fileManifest("folder/sub/file", 2)
	m.Entries = append(m.Entries, Entry{Path: "folder", Dir: true, Mode: 0}, Entry{Path: "folder/sub", Dir: true, Mode: 0o500})
	result, err := Receive(context.Background(), bytes.NewReader(rawBundle(t, m, []byte("ab"))), ReceiveOptions{Root: root, MaxBytes: 2})
	if err != nil {
		t.Fatal(err)
	}
	if err := Prune(root, 0, 0); err != nil {
		t.Fatalf("prune read-only bundle %s: %v", result.Dir, err)
	}
	assertEmpty(t, root)
}

func TestPlanErrorsAndSourceReplacement(t *testing.T) {
	first := testSource(t, "same", "a")
	second := testSource(t, "same", "b")
	if _, _, _, err := Plan([]string{first, second}); err == nil {
		t.Fatal("duplicate base names accepted")
	}
	if _, _, _, err := Plan([]string{filepath.Join(t.TempDir(), "missing")}); err == nil {
		t.Fatal("missing source accepted")
	}
	if _, _, _, err := Plan([]string{"."}); err == nil {
		t.Fatal("ambiguous root accepted")
	}
	entries, _, total, err := Plan([]string{first})
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Remove(first); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(second, first); err != nil {
			t.Fatal(err)
		}
		if err := Send(context.Background(), io.Discard, Manifest{Purpose: PurposeClipboard, Entries: entries, TotalBytes: total}, nil, []string{first}, nil); err == nil {
			t.Fatal("sent symlink replacement")
		}
	}
	if err := Send(context.Background(), io.Discard, Manifest{Purpose: PurposeClipboard, PNGSize: 2, TotalBytes: 2}, []byte("x"), nil, nil); err == nil {
		t.Fatal("PNG mismatch accepted")
	}
}

func testSource(t *testing.T, name, data string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPrune(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	for i := 0; i < 12; i++ {
		name := filepath.Join(root, fmt.Sprintf("%02d", i))
		if err := os.Mkdir(name, 0o700); err != nil {
			t.Fatal(err)
		}
		stamp := now.Add(-time.Duration(i) * time.Hour)
		if i == 0 {
			stamp = now.Add(-48 * time.Hour)
		}
		if err := os.Chtimes(name, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	if err := Prune(root, 3, 24*time.Hour, filepath.Join(root, "00", "file"), filepath.Join(root, "11")); err != nil {
		t.Fatal(err)
	}
	items, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, item := range items {
		names = append(names, item.Name())
	}
	if strings.Join(names, ",") != "00,01,02,03,11" {
		t.Fatalf("prune retained %v", names)
	}
	if err := Prune(root, 0, time.Nanosecond); err != nil {
		t.Fatal(err)
	}
	assertEmpty(t, root)
	if err := Prune(filepath.Join(root, "missing"), 10, time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := Prune(root, -1, time.Hour); err == nil {
		t.Fatal("negative keep accepted")
	}
}
