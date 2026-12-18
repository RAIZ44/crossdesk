//go:build darwin

package platform

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/RAIZ44/crossdesk/internal/keymap"
)

func TestDarwinPathsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	paths := []string{filepath.Join(dir, "one\nfile % #.txt"), filepath.Join(dir, "日本語.txt"), filepath.Join(dir, "folder")}
	for _, path := range paths[:2] {
		if err := os.WriteFile(path, []byte("test"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(paths[2], 0o700); err != nil {
		t.Fatal(err)
	}
	encoded, err := darwinEncodePaths(paths)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Count(encoded, []byte{0}) != len(paths) {
		t.Fatalf("wrong separators: %q", encoded)
	}
	decoded, err := darwinDecodePaths(encoded)
	if err != nil || !reflect.DeepEqual(decoded, paths) {
		t.Fatalf("decode = %q, %v; want %q", decoded, err, paths)
	}
	for _, path := range []string{"relative", "", "/bad\x00path", "/bad\xffpath", filepath.Join(dir, "missing")} {
		if _, err := darwinEncodePaths([]string{path}); err == nil {
			t.Errorf("accepted %q", path)
		}
	}
	if _, err := darwinEncodePaths([]string{filepath.Join(dir, "missing")}); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing file error lost: %v", err)
	}
}

func TestDarwinPathsRejectMalformed(t *testing.T) {
	for _, data := range [][]byte{[]byte("/no-terminator"), {0}, []byte("relative\x00"), []byte("/bad\xff\x00"), []byte("/ok\x00\x00"), []byte("/ok\x00/truncated")} {
		if _, err := darwinDecodePaths(data); err == nil {
			t.Errorf("accepted %q", data)
		}
	}
	if paths, err := darwinDecodePaths(nil); len(paths) != 0 || err != nil {
		t.Fatalf("empty decode = %q, %v", paths, err)
	}
	if data, err := darwinEncodePaths(nil); len(data) != 0 || err != nil {
		t.Fatalf("empty encode = %q, %v", data, err)
	}
}

func TestDarwinNormalizeText(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"", ""}, {"日本語\ntext", "日本語\ntext"},
		{"a\r\nb\nc\rd", "a\nb\nc\rd"},
		{"a\x00b", "a\x00b"}, {"bad\xff\xfeUTF-8", "bad�UTF-8"},
	} {
		if got := darwinNormalizeText(tc.in); got != tc.want {
			t.Errorf("normalize(%q) = %q; want %q", tc.in, got, tc.want)
		}
	}
}

func TestDarwinDragRejectsBeforeInjection(t *testing.T) {
	p := &darwinPlatform{closed: true}
	if err := p.BeginDrag(nil); err == nil {
		t.Fatal("BeginDrag accepted no paths")
	}
	if err := p.BeginDrag([]string{"relative"}); err == nil {
		t.Fatal("BeginDrag accepted a relative path")
	}
	if err := p.BeginDrag([]string{t.TempDir()}); !errors.Is(err, errClosed) {
		t.Fatalf("BeginDrag on closed platform = %v", err)
	}
	if err := p.CancelLocalDrag(); !errors.Is(err, errClosed) {
		t.Fatalf("CancelLocalDrag on closed platform = %v", err)
	}
	if err := p.CancelDrag(); err != nil {
		t.Fatalf("idle CancelDrag on closed platform = %v", err)
	}
	if p.injButtons != 0 || p.dragRequest != nil {
		t.Fatal("rejected request left injected state")
	}
}

func TestDarwinMainRejectsInvalidCalls(t *testing.T) {
	if err := Main(nil); err == nil {
		t.Fatal("Main accepted nil")
	}
	// testing runs test functions on worker goroutines; init keeps the
	// process main thread locked to the test runner. No AppKit is started.
	called := false
	if err := Main(func() error { called = true; return nil }); err == nil || called {
		t.Fatalf("Main on a worker thread: error=%v called=%v", err, called)
	}
}

func TestDarwinFailedMediaInjectionPreservesReleaseState(t *testing.T) {
	if darwinMainStarted.Load() {
		t.Skip("requires no AppKit media templates; never posts input")
	}
	p0, err := New()
	if err != nil {
		t.Fatal(err)
	}
	p := p0.(*darwinPlatform)
	defer p.Close()
	if err := p.InjectKey(keymap.KeyVolumeUp, true); !errors.Is(err, errEventCreate) {
		t.Fatalf("media injection before Main: %v", err)
	}
	if p.inj.keys.has(keymap.KeyVolumeUp) {
		t.Fatal("failed media down changed injected state")
	}
	p.inj.keys.set(keymap.KeyVolumeUp, true)
	if err := p.InjectKey(keymap.KeyVolumeUp, false); !errors.Is(err, errEventCreate) {
		t.Fatalf("failed media release: %v", err)
	}
	if !p.inj.keys.has(keymap.KeyVolumeUp) {
		t.Fatal("failed media up lost state needed for retry")
	}
}

func TestDarwinObservedFiles(t *testing.T) {
	press := &darwinDragSnapshot{seq: 12}
	for _, current := range []*darwinDragSnapshot{nil, {seq: 11, paths: []string{"/old"}}, {seq: 12, paths: []string{"/stale"}}, {seq: 13}} {
		if paths, ok := darwinObservedFiles(press, current); ok || paths != nil {
			t.Fatalf("stale or incomplete drag detected: %q %v", paths, ok)
		}
	}
	current := &darwinDragSnapshot{seq: 13, paths: []string{"/new"}}
	if paths, ok := darwinObservedFiles(nil, current); ok || paths != nil {
		t.Fatal("detected a drag without a physical press")
	}
	paths, ok := darwinObservedFiles(press, current)
	if !ok || !reflect.DeepEqual(paths, current.paths) {
		t.Fatalf("new drag = %q %v", paths, ok)
	}
	paths[0] = "mutated"
	if current.paths[0] != "/new" {
		t.Fatal("returned paths alias the shared snapshot")
	}
}

func TestDarwinDragPhysicalLifecycle(t *testing.T) {
	defer darwinDragPasteboard.Store(nil)
	p := &darwinPlatform{}
	darwinDragPasteboard.Store(&darwinDragSnapshot{seq: 10, paths: []string{"/old"}})
	p.recordDragPress(10)
	if _, ok := p.DraggedFiles(); ok {
		t.Fatal("old pasteboard detected as a new drag")
	}
	darwinDragPasteboard.Store(&darwinDragSnapshot{seq: 11, paths: []string{"/new"}})
	if paths, ok := p.DraggedFiles(); !ok || len(paths) != 1 || paths[0] != "/new" {
		t.Fatalf("drag = %q %v", paths, ok)
	}
	p.observeDragButton(false)
	if _, ok := p.DraggedFiles(); ok {
		t.Fatal("drag remained after release")
	}
	p.recordDragPress(11)
	if _, ok := p.DraggedFiles(); ok {
		t.Fatal("a new press reused an old drag")
	}
	if err := p.CancelDrag(); err != nil {
		t.Fatalf("idle CancelDrag = %v", err)
	}
	if p.injButtons != 0 {
		t.Fatal("idle CancelDrag changed button state")
	}
}

func TestDarwinDragObservationConcurrent(t *testing.T) {
	defer darwinDragPasteboard.Store(nil)
	p := &darwinPlatform{}
	var workers sync.WaitGroup
	workers.Add(3)
	go func() {
		defer workers.Done()
		for seq := uint64(1); seq <= 2000; seq++ {
			darwinDragPasteboard.Store(&darwinDragSnapshot{seq: seq, paths: []string{"/file"}})
		}
	}()
	go func() {
		defer workers.Done()
		for i := 0; i < 2000; i++ {
			p.recordDragPress(uint64(i))
			p.observeDragButton(false)
		}
	}()
	go func() {
		defer workers.Done()
		for i := 0; i < 2000; i++ {
			p.DraggedFiles()
		}
	}()
	workers.Wait()
}

func FuzzDarwinDecodePaths(f *testing.F) {
	for _, seed := range []string{"", "/a\x00", "/日本語\x00/a\n\x00", "/a\x00\x00", "relative\x00"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, input string) {
		paths, err := darwinDecodePaths([]byte(input))
		if err == nil {
			var encoded []byte
			for _, path := range paths {
				encoded = append(encoded, path...)
				encoded = append(encoded, 0)
			}
			if string(encoded) != input {
				t.Fatalf("successful parse did not preserve bytes: %q", input)
			}
		}
	})
}
