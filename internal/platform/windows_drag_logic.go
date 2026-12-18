package platform

import (
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

const winDetectorTTL = 300 * time.Millisecond

func winRecordPhysicalLeft(held *atomic.Bool, epoch *atomic.Uint64, down bool) {
	if down {
		// Mouse button downs do not auto-repeat. Even if a release was lost
		// on the secure desktop, every new down starts a fresh drag epoch.
		epoch.Add(1)
	}
	held.Store(down)
}

const (
	winDragDrop       = 0x00040100 // DRAGDROP_S_DROP
	winDragCancel     = 0x00040101 // DRAGDROP_S_CANCEL
	winDefaultCursors = 0x00040102 // DRAGDROP_S_USEDEFAULTCURSORS
)

func winDragDecision(cancelled, escape, left bool) uintptr {
	// Cancellation must win over a button release, including cancellation
	// recorded before SHDoDragDrop starts or before Escape reaches its queue.
	if cancelled || escape {
		return winDragCancel
	}
	if !left {
		return winDragDrop
	}
	return 0
}

type winDragRequest struct {
	paths     []string
	started   chan error
	startOnce sync.Once
	mu        sync.Mutex // cancellation and initial SendInput must be ordered
	cancelled bool
	armed     bool // STA thread only: our tagged down has been injected
	entered   bool // STA thread only: Shell setup/modal call owns completion
	live      bool // STA thread only: modal loop confirmed startup
}

func (r *winDragRequest) signal(err error) { r.startOnce.Do(func() { r.started <- err }) }

// abortPending is called by the STA, including its nested modal message loop.
// A request cancelled before entering SHDoDragDrop has no modal loop to unwind.
func (r *winDragRequest) abortPending(stopping bool) (cancelled, pending bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cancelled = r.cancelled || stopping
	return r.cancelled, r.cancelled && !r.entered
}

// winDropState contains no OS pointers. An epoch is one physical left press;
// cached paths cannot survive a release or leak into the next press.
type winDropState struct {
	mu       sync.Mutex
	epoch    uint64
	visible  bool
	lastPoll time.Time
	paths    []string
}

func (s *winDropState) poll(now time.Time, left bool, epoch uint64) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !left || epoch != s.epoch || now.Sub(s.lastPoll) >= winDetectorTTL {
		s.paths = nil
	}
	s.epoch, s.visible, s.lastPoll = epoch, left, now
	return slices.Clone(s.paths)
}

func (s *winDropState) alive(now time.Time, left bool, epoch uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !left || epoch != s.epoch || now.Sub(s.lastPoll) >= winDetectorTTL {
		s.visible, s.paths = false, nil
	}
	return s.visible
}

func (s *winDropState) enter(paths []string, epoch uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.visible && s.epoch == epoch {
		s.paths = slices.Clone(paths)
	}
}

func (s *winDropState) leave() {
	s.mu.Lock()
	s.paths = nil
	s.mu.Unlock()
}

func (s *winDropState) hide() {
	s.mu.Lock()
	s.visible, s.paths = false, nil
	s.mu.Unlock()
}
