package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RAIZ44/crossdesk/internal/core"
	"github.com/RAIZ44/crossdesk/internal/platform"
	"github.com/RAIZ44/crossdesk/internal/proto"
)

func TestEditLayoutAlwaysNewest(t *testing.T) {
	dir := t.TempDir()
	if l, err := loadLayout(dir); l != nil || err != nil {
		t.Fatalf("nothing saved: %v, %v", l, err)
	}
	first, err := editLayout(dir, proto.Layout{Side: proto.SideRight, Offset: 0.25, Scale: 0.8})
	if err != nil {
		t.Fatal(err)
	}
	// The other computer's clock may be ahead of this one's.
	ahead := first
	ahead.Rev += 1_000_000
	if err := writeJSON(filepath.Join(dir, layoutName), toLayoutFile(ahead)); err != nil {
		t.Fatal(err)
	}
	next, err := editLayout(dir, proto.Layout{Side: proto.SideTop, Auto: true})
	if err != nil || next.Rev != ahead.Rev+1 {
		t.Fatalf("got %+v, %v", next, err)
	}
	if l, err := loadLayout(dir); err != nil || *l != next {
		t.Fatalf("loaded %+v, %v", l, err)
	}
	if _, err := editLayout(dir, proto.Layout{Side: proto.SideTop, Scale: 0}); err == nil {
		t.Fatal("saved an invalid arrangement")
	}
}

func TestScreenFilesWorker(t *testing.T) {
	dir := t.TempDir()
	applied := make(chan proto.Layout, 4)
	f := newScreenFiles(dir, "darwin", "mac", t.Logf)
	stop := f.start(func(l proto.Layout) { applied <- l }, nil)

	want, err := editLayout(dir, proto.Layout{Side: proto.SideBottom, Scale: 1})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-applied:
		if got != want {
			t.Fatalf("applied %+v, want %+v", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("an edit was not applied")
	}

	mine := []platform.Rect{{MaxX: 1512, MaxY: 982}}
	f.saveScreens(core.Screens{Mine: mine, Connected: true, PeerName: "pc", PeerOS: "windows", PeerH: 1440, Side: proto.SideRight})
	f.saveLayout(proto.Layout{Side: proto.SideLeft, Scale: 1, Rev: want.Rev - 1}) // stale
	stop()
	if l, _ := loadLayout(dir); *l != want {
		t.Fatalf("a stale arrangement replaced the edit: %+v", l)
	}
	var s screensFile
	if err := readJSON(filepath.Join(dir, screensName), &s); err != nil {
		t.Fatal(err)
	}
	if s.Connected || !s.Stopped || s.Side != "right" || s.PeerSyncs || s.Peer.Name != "pc" || len(s.Peer.Displays) != 1 || s.Peer.Displays[0].H() != 1440 {
		t.Fatalf("saved %+v", s)
	}
	// The other computer is remembered for the next start.
	if again := newScreenFiles(dir, "darwin", "mac", t.Logf); again.last.Peer.Name != "pc" {
		t.Fatalf("remembered %+v", again.last)
	}
}

func TestArrangeServer(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AppData", t.TempDir())
	dir := t.TempDir()
	if err := writeJSON(filepath.Join(dir, screensName), screensFile{
		Me: screenInfo{OS: "darwin", Displays: []platform.Rect{{MaxX: 10, MaxY: 10}}}, Connected: true,
	}); err != nil {
		t.Fatal(err)
	}
	quit := false
	s := &arrangeServer{dir: dir, token: "secret", host: "127.0.0.1:1", mine: func() (screenInfo, error) {
		return screenInfo{Name: "live", Displays: []platform.Rect{{MaxX: 20, MaxY: 10}}}, nil
	}, quit: func() { quit = true }}
	do := func(method, path, host, token, body string) *http.Response {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Host = host
		if token != "" {
			r.Header.Set("X-Crossdesk-Token", token)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w.Result()
	}
	const good = `{"side":"top","offset":0.5,"scale":1.2}`
	for _, tc := range []struct {
		name, method, path, host, token, body string
		status                                int
	}{
		{"page", "GET", "/", s.host, "", "", 200},
		{"page by another name", "GET", "/", "evil.example", "", "", 403},
		{"state without token", "GET", "/state", s.host, "", "", 403},
		{"save without token", "POST", "/layout", s.host, "", good, 403},
		{"save with wrong token", "POST", "/layout", s.host, "guess", good, 403},
		{"save by another name", "POST", "/layout", "evil.example", "secret", good, 403},
		{"done without token", "POST", "/done", s.host, "", "", 403},
		{"save by GET", "GET", "/layout", s.host, "secret", "", 404},
		{"not JSON", "POST", "/layout", s.host, "secret", "x", 400},
		{"no side", "POST", "/layout", s.host, "secret", `{"side":"none","scale":1}`, 400},
		{"zero scale", "POST", "/layout", s.host, "secret", `{"side":"top"}`, 400},
	} {
		if r := do(tc.method, tc.path, tc.host, tc.token, tc.body); r.StatusCode != tc.status {
			t.Errorf("%s: status %d, want %d", tc.name, r.StatusCode, tc.status)
		}
	}
	if l, _ := loadLayout(dir); l != nil || quit {
		t.Fatalf("a rejected request took effect: %+v, %v", l, quit)
	}

	r := do("POST", "/layout", s.host, "secret", good)
	var st arrangeState
	if err := json.NewDecoder(r.Body).Decode(&st); err != nil || st.Layout == nil || st.Layout.Side != "top" || !st.Running || !st.Connected {
		t.Fatalf("state %+v, %v", st, err)
	}
	if l, err := loadLayout(dir); err != nil || l.Side != proto.SideTop || l.Offset != 0.5 || l.Scale != 1.2 || l.Rev < 1_700_000_000_000 {
		t.Fatalf("saved %+v, %v", l, err)
	}

	// An app that stopped without a goodbye must not look alive.
	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(filepath.Join(dir, screensName), old, old); err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(do("GET", "/state", s.host, "secret", "").Body)
	if !strings.Contains(string(b), `"running":false`) || !strings.Contains(string(b), `"connected":false`) || !strings.Contains(string(b), `"live"`) {
		t.Fatalf("stale state: %s", b)
	}
	// One that said goodbye is not running, however fresh the file.
	if err := writeJSON(filepath.Join(dir, screensName), screensFile{
		Me: screenInfo{Displays: []platform.Rect{{MaxX: 10, MaxY: 10}}}, Side: "left", Stopped: true,
	}); err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(do("GET", "/state", s.host, "secret", "").Body)
	if !strings.Contains(string(b), `"running":false`) || !strings.Contains(string(b), `"side":"none"`) {
		t.Fatalf("stopped state: %s", b)
	}
	do("POST", "/done", s.host, "secret", "")
	if !quit {
		t.Fatal("Done did not stop the server")
	}
}

func TestSaveSideReplacesArrangement(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("AppData", home)
	dir, err := configDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := saveSideLayout("left"); err != nil {
		t.Fatal(err)
	}
	if l, err := loadLayout(dir); err != nil || l == nil || l.Side != proto.SideLeft || !l.Auto {
		t.Fatalf("saved %+v, %v", l, err)
	}
	drawn, err := editLayout(dir, proto.Layout{Side: proto.SideRight, Offset: 0.3, Scale: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := saveSideLayout("sideways"); err == nil {
		t.Fatal("accepted an unknown side")
	}
	if err := saveSideLayout("Right"); err != nil {
		t.Fatal(err)
	}
	if l, err := loadLayout(dir); err != nil || *l != drawn {
		t.Fatalf("the same side changed the arrangement: %+v, %v", l, err)
	}
	if err := saveSideLayout("left"); err != nil {
		t.Fatal(err)
	}
	if l, err := loadLayout(dir); err != nil || l == nil || l.Side != proto.SideLeft || !l.Auto {
		t.Fatalf("saved %+v, %v", l, err)
	}
	for range 2 {
		if err := saveSideLayout("none"); err != nil {
			t.Fatal(err)
		}
		if l, err := loadLayout(dir); l != nil || err != nil {
			t.Fatalf("after none: %+v, %v", l, err)
		}
	}
}

func TestConcurrentSavesKeepOrder(t *testing.T) {
	dir := t.TempDir()
	s := &arrangeServer{dir: dir, token: "x", host: "h", mine: func() (screenInfo, error) {
		return screenInfo{Displays: []platform.Rect{{MaxX: 1, MaxY: 1}}}, nil
	}}
	revs := make(chan int64, 50)
	for range cap(revs) {
		go func() {
			r := httptest.NewRequest("POST", "/layout", strings.NewReader(`{"side":"top","scale":1}`))
			r.Host = "h"
			r.Header.Set("X-Crossdesk-Token", "x")
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			var st arrangeState
			_ = json.NewDecoder(w.Body).Decode(&st)
			revs <- st.Layout.Rev
		}()
	}
	var last int64
	for range cap(revs) {
		last = max(last, <-revs)
	}
	// Each edit got its own Rev, so the newest is at least 49 above the first.
	l, err := loadLayout(dir)
	if err != nil || l.Rev != last {
		t.Fatalf("saved %+v, %v; newest reply %d", l, err, last)
	}
}

func TestStateSurvivesDamagedFiles(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AppData", t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, screensName)
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	s := &arrangeServer{dir: dir, mine: func() (screenInfo, error) {
		return screenInfo{Displays: []platform.Rect{{MaxX: 1, MaxY: 1}}}, nil
	}}
	if st, err := s.state(); err != nil || st.Running || len(st.Me.Displays) != 1 {
		t.Fatalf("%+v, %v", st, err)
	}
}

func TestFailedWritesAreRetried(t *testing.T) {
	// A file where the directory should be makes every write fail.
	dir := filepath.Join(t.TempDir(), "Crossdesk")
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f := newScreenFiles(dir, "darwin", "mac", t.Logf)
	l := proto.Layout{Side: proto.SideLeft, Scale: 1, Rev: 7}
	f.saveScreens(core.Screens{Mine: []platform.Rect{{MaxX: 1, MaxY: 1}}, Side: proto.SideLeft, Layout: &l})
	f.saveLayout(l)
	f.flush()
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	f.flush()
	if got, err := loadLayout(dir); err != nil || got == nil || *got != l {
		t.Fatalf("layout %+v, %v", got, err)
	}
	var s screensFile
	if err := readJSON(filepath.Join(dir, screensName), &s); err != nil || s.Side != "left" || s.Layout == nil {
		t.Fatalf("screens %+v, %v", s, err)
	}
}
