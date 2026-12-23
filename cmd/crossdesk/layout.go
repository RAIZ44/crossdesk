package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/RAIZ44/crossdesk/internal/core"
	"github.com/RAIZ44/crossdesk/internal/platform"
	"github.com/RAIZ44/crossdesk/internal/proto"
)

// The running app and the arrange page are separate processes that share two
// small files in the config directory. layout.json holds the arrangement.
// Either process writes it and the app applies changes while running.
// screens.json holds the displays of both computers. Only the app writes it,
// and refreshes its modification time as a sign of life.
const (
	layoutName    = "layout.json"
	screensName   = "screens.json"
	filePoll      = 500 * time.Millisecond
	aliveInterval = 5 * time.Second
	aliveLimit    = 15 * time.Second
)

type layoutFile struct {
	Side   string  `json:"side"`
	Auto   bool    `json:"auto,omitempty"`
	Offset float64 `json:"offset"`
	Scale  float64 `json:"scale"`
	Rev    int64   `json:"rev"`
}

type screenInfo struct {
	Name     string          `json:"name"`
	OS       string          `json:"os"`
	Displays []platform.Rect `json:"displays"`
}

type screensFile struct {
	Me        screenInfo `json:"me"`
	Peer      screenInfo `json:"peer"`
	Connected bool       `json:"connected"`
	// PeerSyncs is false for an older version, which neither sends its
	// displays nor follows an arrangement made here.
	PeerSyncs bool   `json:"peerSyncs"`
	Side      string `json:"side"`   // where the peer is, as used now
	Pinned    bool   `json:"pinned"` // --peer-side on either computer decides Side
	Stopped   bool   `json:"stopped"`
	// Layout is the arrangement in use. layout.json may have been removed.
	Layout *layoutFile `json:"layout,omitempty"`
}

func toLayoutFile(l proto.Layout) layoutFile {
	return layoutFile{Side: l.Side.String(), Auto: l.Auto, Offset: l.Offset, Scale: l.Scale, Rev: l.Rev}
}

func (f layoutFile) layout() (proto.Layout, error) {
	side, err := proto.ParseSide(f.Side)
	if err != nil {
		return proto.Layout{}, err
	}
	l := proto.Layout{Side: side, Auto: f.Auto, Offset: f.Offset, Scale: f.Scale, Rev: f.Rev}
	if !l.Valid() {
		return proto.Layout{}, errors.New("invalid screen arrangement")
	}
	return l, nil
}

// loadLayout returns nil without an error when nothing was saved.
func loadLayout(dir string) (*proto.Layout, error) {
	var f layoutFile
	if err := readJSON(filepath.Join(dir, layoutName), &f); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	l, err := f.layout()
	if err != nil {
		return nil, err
	}
	return &l, nil
}

// editLayout saves l as the newest arrangement, whatever its Rev. A clock
// that runs behind the other computer's must not make the edit look stale.
func editLayout(dir string, l proto.Layout) (proto.Layout, error) {
	l.Rev = time.Now().UnixMilli()
	if old, _ := loadLayout(dir); old != nil && old.Rev >= l.Rev {
		l.Rev = old.Rev + 1
	}
	if !l.Valid() {
		return l, errors.New("invalid screen arrangement")
	}
	return l, writeJSON(filepath.Join(dir, layoutName), toLayoutFile(l))
}

// saveSideLayout makes --save-side win over an older arrangement on either
// computer. One with the same side is kept (the core does so for the other
// computer's), because installing and updating ask for the side. "none"
// forgets this computer's copy and follows the other's.
func saveSideLayout(name string) error {
	dir, err := configDir()
	if err != nil {
		return err
	}
	side, err := proto.ParseSide(strings.ToLower(name))
	if err != nil {
		return err
	}
	if side == proto.SideNone {
		if err := os.Remove(filepath.Join(dir, layoutName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	if old, err := loadLayout(dir); err == nil && old != nil && old.Side == side {
		return nil
	}
	_, err = editLayout(dir, proto.Layout{Side: side, Auto: true})
	return err
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	// Windows can refuse a read while another process replaces the file.
	for try := 0; err != nil && !errors.Is(err, fs.ErrNotExist) && try < 5; try++ {
		time.Sleep(20 * time.Millisecond)
		b, err = os.ReadFile(path)
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func writeJSON(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	// Windows refuses to replace a file while another process reads it.
	for try := 0; ; try++ {
		if err = writeConfigFile(path, string(b)); err == nil || try == 5 {
			return err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// screenFiles connects a running core to the two files. The core's callbacks
// only store a value and wake the worker, so they never wait for the disk.
type screenFiles struct {
	dir  string
	logf func(string, ...any)

	mu      sync.Mutex
	layout  *proto.Layout // adopted from the peer, not saved yet
	screens *core.Screens // not saved yet
	wake    chan struct{}

	// Owned by the worker.
	last   screensFile
	dirty  bool // last is not saved yet
	warned bool
}

func newScreenFiles(dir, os, name string, logf func(string, ...any)) *screenFiles {
	f := &screenFiles{dir: dir, logf: logf, wake: make(chan struct{}, 1)}
	// Remember the other computer from last time, so its screens can be
	// arranged before it is back.
	_ = readJSON(filepath.Join(dir, screensName), &f.last)
	f.last.Me = screenInfo{Name: name, OS: os}
	f.last.Connected, f.last.Pinned, f.last.Stopped = false, false, false
	return f
}

func (f *screenFiles) saveLayout(l proto.Layout) {
	f.mu.Lock()
	f.layout = &l
	f.mu.Unlock()
	f.signal()
}

func (f *screenFiles) saveScreens(s core.Screens) {
	f.mu.Lock()
	f.screens = &s
	f.mu.Unlock()
	f.signal()
}

func (f *screenFiles) signal() {
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

// start runs the worker until the returned function is called.
func (f *screenFiles) start(apply func(proto.Layout), current *proto.Layout) (stop func()) {
	var seen proto.Layout
	if current != nil {
		seen = *current
	}
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		poll := time.NewTicker(filePoll)
		defer poll.Stop()
		alive := time.NewTicker(aliveInterval)
		defer alive.Stop()
		for {
			select {
			case <-quit:
				f.flush()
				f.last.Connected, f.last.Pinned, f.last.Stopped = false, false, true
				f.dirty = true
				f.writeScreens()
				return
			case <-f.wake:
				f.flush()
			case now := <-alive.C:
				if !f.dirty { // else the file is from an earlier state
					_ = os.Chtimes(filepath.Join(f.dir, screensName), now, now)
				}
			case <-poll.C:
				f.flush() // retry what could not be written
				// The file is replaced whole, so a failed read is transient
				// or a hand edit. Keep the current arrangement.
				if l, _ := loadLayout(f.dir); l != nil && *l != seen {
					seen = *l // the core ignores it unless it is newer
					apply(*l)
				}
			}
		}
	}()
	return func() { close(quit); <-done }
}

func (f *screenFiles) flush() {
	f.mu.Lock()
	l, s := f.layout, f.screens
	f.layout, f.screens = nil, nil
	f.mu.Unlock()
	if l != nil {
		// Don't undo an edit the arrange page saved a moment ago.
		if old, _ := loadLayout(f.dir); old == nil || l.Newer(*old) {
			err := writeJSON(filepath.Join(f.dir, layoutName), toLayoutFile(*l))
			f.report(err)
			if err != nil {
				f.mu.Lock()
				if f.layout == nil {
					f.layout = l // try again later
				}
				f.mu.Unlock()
			}
		}
	}
	if s != nil {
		f.last.Me.Displays = s.Mine
		f.last.Connected, f.last.Pinned = s.Connected, s.Pinned
		f.last.Side = s.Side.String()
		f.last.Layout = nil
		if s.Layout != nil {
			l := toLayoutFile(*s.Layout)
			f.last.Layout = &l
		}
		if s.Connected {
			f.last.Peer = screenInfo{Name: s.PeerName, OS: s.PeerOS, Displays: s.Peer}
			f.last.PeerSyncs = len(s.Peer) > 0
			if len(s.Peer) == 0 && s.PeerH > 0 {
				// An older version tells only the height. Draw a common shape.
				f.last.Peer.Displays = []platform.Rect{{MaxX: s.PeerH * 16 / 9, MaxY: s.PeerH}}
			}
		}
		f.dirty = true
	}
	f.writeScreens()
}

func (f *screenFiles) writeScreens() {
	if !f.dirty {
		return
	}
	err := writeJSON(filepath.Join(f.dir, screensName), f.last)
	f.dirty = err != nil
	f.report(err)
}

func (f *screenFiles) report(err error) {
	if err != nil && !f.warned {
		f.warned = true
		f.logf("WARNING: cannot save the screen arrangement: %v", err)
	}
}
