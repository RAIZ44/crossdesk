package platform

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestWinDragStartupOnlyOnce(t *testing.T) {
	r := &winDragRequest{started: make(chan error, 1)}
	want := errors.New("startup failed")
	r.signal(want)
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); r.signal(nil) }()
	}
	wg.Wait()
	if got := <-r.started; got != want {
		t.Fatalf("startup result replaced: %v", got)
	}
	select {
	case <-r.started:
		t.Fatal("duplicate startup result")
	default:
	}
}

func TestWinDropState(t *testing.T) {
	var s winDropState
	now := time.Unix(100, 0)
	if got := s.poll(now, false, 0); len(got) != 0 || s.alive(now, false, 0) {
		t.Fatal("visible without left button")
	}
	s.poll(now, true, 1)
	if !s.alive(now, true, 1) {
		t.Fatal("detector not shown")
	}
	paths := []string{`C:\one`}
	s.enter(paths, 1)
	paths[0] = "mutated"
	got := s.poll(now.Add(50*time.Millisecond), true, 1)
	if len(got) != 1 || got[0] != `C:\one` {
		t.Fatalf("lost paths: %v", got)
	}
	got[0] = "mutated"
	if s.poll(now.Add(100*time.Millisecond), true, 1)[0] != `C:\one` {
		t.Fatal("snapshot aliases detector")
	}
	s.leave()
	if len(s.poll(now.Add(150*time.Millisecond), true, 1)) != 0 {
		t.Fatal("stale DragLeave")
	}
	s.enter([]string{`C:\two`}, 1)
	if s.alive(now.Add(450*time.Millisecond), true, 1) {
		t.Fatal("detector survived 300ms without polling")
	}
	if len(s.poll(now.Add(time.Second), true, 1)) != 0 {
		t.Fatal("expired paths survived")
	}
	s.enter([]string{`C:\three`}, 1)
	if len(s.poll(now.Add(time.Second), true, 2)) != 0 {
		t.Fatal("paths survived a new physical press")
	}
	s.enter([]string{`C:\four`}, 2)
	s.hide()
	if s.alive(now.Add(time.Second), true, 2) {
		t.Fatal("hide failed")
	}
	s.enter([]string{`C:\late`}, 2)
	if len(s.poll(now.Add(time.Second), false, 2)) != 0 {
		t.Fatal("late callback restored hidden paths")
	}
}

func TestWinDropStateConcurrent(t *testing.T) {
	var s winDropState
	var wg sync.WaitGroup
	for n := 0; n < 8; n++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				s.poll(time.Now(), true, 1)
				s.enter([]string{`C:\file`}, 1)
				s.alive(time.Now(), true, 1)
				s.leave()
				s.hide()
			}
		}()
	}
	wg.Wait()
}

func TestWinDragCancelBeforeAndDuringModalLoop(t *testing.T) {
	for _, entered := range []bool{false, true} {
		for _, cancelled := range []bool{false, true} {
			for _, stopping := range []bool{false, true} {
				r := &winDragRequest{entered: entered, cancelled: cancelled}
				abort, pending := r.abortPending(stopping)
				if abort != (cancelled || stopping) || pending != (abort && !entered) {
					t.Fatalf("entered=%v cancelled=%v stopping=%v: abort=%v pending=%v", entered, cancelled, stopping, abort, pending)
				}
				// A cancelled startup or shutdown must cancel even if its
				// injected release reaches OLE before its injected Escape.
				if abort && winDragDecision(r.cancelled, false, false) != winDragCancel {
					t.Fatal("cancellation became a drop")
				}
			}
		}
	}
	if winDragDecision(false, false, true) != 0 ||
		winDragDecision(false, false, false) != winDragDrop ||
		winDragDecision(false, true, true) != winDragCancel ||
		winDragDecision(false, true, false) != winDragCancel {
		t.Fatal("incorrect OLE input decisions")
	}
}

func TestWinDropStateLateDataObject(t *testing.T) {
	var s winDropState
	now := time.Now()
	s.poll(now, true, 1)
	// GetData began in press 1; press 2 starts while the cross-process
	// call is pending. Its eventual response must not enter press 2.
	s.poll(now, false, 1)
	s.poll(now, true, 2)
	s.enter([]string{`C:\stale`}, 1)
	if got := s.poll(now, true, 2); len(got) != 0 {
		t.Fatalf("late paths leaked into a new drag: %v", got)
	}
	s.enter([]string{`C:\current`}, 2)
	if got := s.poll(now, true, 2); len(got) != 1 || got[0] != `C:\current` {
		t.Fatalf("current paths lost: %v", got)
	}
}

func TestWinDropStateMissedPhysicalRelease(t *testing.T) {
	var held atomic.Bool
	var epoch atomic.Uint64
	var s winDropState
	now := time.Now()
	winRecordPhysicalLeft(&held, &epoch, true)
	s.poll(now, held.Load(), epoch.Load())
	s.enter([]string{`C:\old`}, epoch.Load())
	// The release occurred on a secure desktop and never reached our hook.
	winRecordPhysicalLeft(&held, &epoch, true)
	if epoch.Load() != 2 || !held.Load() {
		t.Fatal("new physical down did not start a new epoch")
	}
	if got := s.poll(now, held.Load(), epoch.Load()); len(got) != 0 {
		t.Fatalf("old paths survived a missed release: %v", got)
	}
	winRecordPhysicalLeft(&held, &epoch, false)
	if held.Load() || epoch.Load() != 2 {
		t.Fatal("release changed the epoch or left the button held")
	}
}
