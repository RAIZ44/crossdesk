package core

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RAIZ44/crossdesk/internal/platform"
	"github.com/RAIZ44/crossdesk/internal/proto"
)

// Keep manager cache writes inside the test's temporary directory on every OS.
func sharingCache(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CACHE_HOME", dir)
	t.Setenv("LocalAppData", dir)
}

type corePair struct {
	source, target *harness
	out, in        *fakeSess
}

func startSharingPair(t *testing.T, sourceCfg, targetCfg Config, setup func(*fakeSess)) corePair {
	t.Helper()
	sharingCache(t)
	source := startCore(t, newFakePlat("darwin", macMain), sourceCfg)
	target := startCore(t, newFakePlat("windows", rect(0, 0, 2560, 1440)), targetCfg)
	out, in := newPipe("mac", "win")
	if setup != nil {
		setup(out)
	}
	source.sess <- out
	target.sess <- in
	eventually(t, "both sharing hellos", func() bool {
		return source.core.readyA.Load() && target.core.readyA.Load()
	})
	return corePair{source, target, out, in}
}

func dragPair(t *testing.T, setup func(*fakeSess)) corePair {
	t.Helper()
	return startSharingPair(t, macConfig(), winConfig(), setup)
}

func testFile(t *testing.T, name string, body []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func (p corePair) startDrag(t *testing.T, paths ...string) {
	t.Helper()
	p.source.plat.mu.Lock()
	p.source.plat.dragPaths = append([]string(nil), paths...)
	p.source.plat.mu.Unlock()
	p.source.plat.button(platform.BtnLeft, true)
	p.source.plat.move(1511, 491, 5, 0)
	p.source.waitState(StateControlling)
	p.target.waitState(StateControlled)
	eventually(t, "source drag cancelled locally", func() bool {
		p.source.plat.mu.Lock()
		defer p.source.plat.mu.Unlock()
		return p.source.plat.localDragCancels == 1
	})
}

func (p corePair) ready(t *testing.T) []string {
	t.Helper()
	var paths []string
	eventually(t, "target BeginDrag", func() bool {
		p.target.plat.mu.Lock()
		defer p.target.plat.mu.Unlock()
		if len(p.target.plat.dragBegins) == 0 {
			return false
		}
		paths = append([]string(nil), p.target.plat.dragBegins[0]...)
		return true
	})
	return paths
}

// Scroll is an input-order marker. Receiving it proves that the preceding
// move reached core, rather than merely sitting in the fake session's queue.
func (p corePair) inputBarrier(t *testing.T) {
	t.Helper()
	p.target.plat.mu.Lock()
	before := len(p.target.plat.scrolls)
	p.target.plat.mu.Unlock()
	p.source.plat.emit(platform.Event{Type: platform.EvScroll, DY: 120})
	eventually(t, "input-order marker", func() bool {
		p.target.plat.mu.Lock()
		defer p.target.plat.mu.Unlock()
		return len(p.target.plat.scrolls) > before
	})
}

func (p corePair) assertFree(t *testing.T) {
	t.Helper()
	p.source.waitState(StateLocal)
	p.target.waitState(StateLocal)
	// State is published after cleanup. Drain any later queued messages too.
	p.source.settle()
	p.target.settle()
	for _, h := range []*harness{p.source, p.target} {
		if h.plat.isGrabbed() {
			t.Error("grab remains after drag cancellation")
		}
		if down := h.plat.anyDown(); down != "" {
			t.Errorf("injected input remains: %s", down)
		}
	}
}

func TestTwoCoresRichClipboardOnLeave(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "inline", true: "stream"}[stream], func(t *testing.T) {
			sourceCfg, targetCfg := macConfig(), winConfig()
			sourceCfg.ClipboardSync, targetCfg.ClipboardSync = true, true
			p := startSharingPair(t, sourceCfg, targetCfg, nil)
			clip := proto.ClipData{Text: "text\nline", HTML: "<b>rich</b>\n", RTF: []byte(`{\rtf1 rich}`)}
			body := []byte("clipboard file contents")
			if stream {
				clip.PNG = []byte("opaque PNG payload")
				clip.Files = []string{testFile(t, "copied.txt", body)}
			}
			p.source.plat.mu.Lock()
			p.source.plat.clip, p.source.plat.clipData = clip.Text, clip
			p.source.plat.mu.Unlock()
			p.source.plat.move(1511, 491, 5, 0)
			p.target.waitState(StateControlled)
			var got proto.ClipData
			eventually(t, "rich clipboard write", func() bool {
				p.target.plat.mu.Lock()
				defer p.target.plat.mu.Unlock()
				if len(p.target.plat.clipWrites) == 0 {
					return false
				}
				got = cloneClip(p.target.plat.clipWrites[0])
				return true
			})
			if got.Text != "text\r\nline" || got.HTML != "<b>rich</b>\r\n" || !bytes.Equal(got.RTF, clip.RTF) || !bytes.Equal(got.PNG, clip.PNG) {
				t.Fatalf("rich clipboard = %+v", got)
			}
			if stream {
				if len(got.Files) != 1 || got.Files[0] == clip.Files[0] {
					t.Fatalf("received file paths = %v", got.Files)
				}
				assertFile(t, got.Files[0], body)
			}
			// Leaving the receiver with its unchanged clipboard must not echo.
			p.target.clk.Advance(time.Second)
			p.source.plat.move(756, 491, -1000, 0)
			p.source.waitState(StateLocal)
			p.target.waitState(StateLocal)
			p.target.settle()
			p.source.settle()
			p.source.plat.mu.Lock()
			writes := len(p.source.plat.clipWrites)
			p.source.plat.mu.Unlock()
			if writes != 0 {
				t.Fatalf("clipboard echoed %d times", writes)
			}
		})
	}
}

func assertFile(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("received %q: %q, %v; want %q", path, got, err, want)
	}
}

func TestTwoCoresDragHappyPath(t *testing.T) {
	p := dragPair(t, nil)
	body := []byte("file dragged across machines")
	path := testFile(t, "dragged.txt", body)
	folder := t.TempDir()
	if err := os.WriteFile(filepath.Join(folder, "nested.txt"), []byte("nested"), 0o600); err != nil {
		t.Fatal(err)
	}
	p.startDrag(t, path, folder)
	paths := p.ready(t)
	p.target.waitLog("drag transfer complete")
	p.source.waitLog("dragging 2 files")
	if len(paths) != 2 {
		t.Fatalf("BeginDrag paths = %v", paths)
	}
	assertFile(t, paths[0], body)
	assertFile(t, filepath.Join(paths[1], "nested.txt"), []byte("nested"))
	if p.target.plat.anyDown() == "" {
		t.Fatal("drag dropped before physical release")
	}
	p.source.plat.move(756, 491, 100, 30)
	eventually(t, "drag cursor moved", func() bool { return p.target.plat.cur().X > 100 })
	p.source.plat.button(platform.BtnLeft, false)
	eventually(t, "completed drag dropped", func() bool { return p.target.plat.anyDown() == "" })
	log := p.target.plat.callLog()
	if !strings.Contains(log, "BeginDrag btn(1,false)") || strings.Contains(log, "CancelDrag") {
		t.Fatalf("drop order: %s", log)
	}
	// Source observed the physical down locally, but its up was suppressed.
	// Returning must release that local down as well.
	p.target.clk.Advance(time.Second)
	p.source.plat.move(756, 491, -1000, 0)
	p.assertFree(t)
	if !strings.Contains(p.source.plat.callLog(), "btn(1,false)") {
		t.Fatal("source did not release local left button after ungrab")
	}
	assertFile(t, paths[0], body)
}

func TestTwoCoresDragDropHeldUntilComplete(t *testing.T) {
	gate := make(chan struct{})
	p := dragPair(t, func(s *fakeSess) { s.bodyGate = gate })
	body := bytes.Repeat([]byte("data"), 40<<10)
	p.startDrag(t, testFile(t, "pending.txt", body))
	paths := p.ready(t)
	if info, err := os.Stat(paths[0]); err != nil || info.Size() != 0 {
		t.Fatalf("placeholder before data: %v, %v", info, err)
	}
	p.source.plat.button(platform.BtnLeft, false)
	p.target.waitLog("waiting for transfer to finish before dropping…")
	before := p.target.plat.cur()
	p.source.plat.move(756, 491, 400, 100)
	p.inputBarrier(t)
	if p.target.plat.cur() != before || p.target.plat.anyDown() == "" {
		t.Fatal("pending drop moved or released")
	}
	close(gate)
	p.target.waitLog("drag transfer complete")
	eventually(t, "held drop released", func() bool { return p.target.plat.anyDown() == "" })
	assertFile(t, paths[0], body)
	if strings.Contains(p.target.plat.callLog(), "CancelDrag") {
		t.Fatal("successful held drop was cancelled")
	}
}

func TestTwoCoresDragButtonUpBeforeReady(t *testing.T) {
	gate := make(chan struct{})
	p := dragPair(t, func(s *fakeSess) { s.streamGate = gate })
	body := []byte("released before manifest")
	p.startDrag(t, testFile(t, "early.txt", body))
	p.source.plat.button(platform.BtnLeft, false)
	p.target.waitLog("waiting for transfer to finish before dropping…")
	p.target.plat.mu.Lock()
	begins := len(p.target.plat.dragBegins)
	p.target.plat.mu.Unlock()
	if begins != 0 || p.target.plat.anyDown() != "" {
		t.Fatal("OS drag began before manifest")
	}
	before := p.target.plat.cur()
	p.source.plat.move(756, 491, 200, 30)
	p.inputBarrier(t)
	if p.target.plat.cur() != before {
		t.Fatal("cursor moved after early button-up")
	}
	close(gate)
	paths := p.ready(t)
	p.target.waitLog("drag transfer complete")
	eventually(t, "early drop delivered", func() bool { return p.target.plat.anyDown() == "" })
	assertFile(t, paths[0], body)
	if !strings.Contains(p.target.plat.callLog(), "BeginDrag btn(1,false)") {
		t.Fatal("early drop did not begin before releasing")
	}
}

func TestTwoCoresDragEscape(t *testing.T) {
	for _, ready := range []bool{false, true} {
		t.Run(map[bool]string{false: "before-ready", true: "held-drop"}[ready], func(t *testing.T) {
			gate := make(chan struct{})
			p := dragPair(t, func(s *fakeSess) {
				if ready {
					s.bodyGate = gate
				} else {
					s.streamGate = gate
				}
			})
			p.startDrag(t, testFile(t, "cancel.txt", []byte("unfinished")))
			if ready {
				p.ready(t)
				p.source.plat.button(platform.BtnLeft, false)
				p.target.waitLog("waiting for transfer")
			}
			p.source.plat.key(hidEscape, true)
			p.assertFree(t)
			// The source forwards Escape and also cancels the transfer. The
			// two travel separately (input message vs. transfer stream), so
			// the target may see either first; both must cancel its drag.
			p.source.waitLog("drag cancelled: Escape")
			p.target.waitLog("drag cancelled")
			if !strings.Contains(p.target.plat.callLog(), "CancelDrag") {
				t.Fatal("Escape did not cancel OS drag")
			}
			p.source.plat.key(hidEscape, false)
			p.source.plat.button(platform.BtnLeft, false)
		})
	}
}

func TestTwoCoresDragSessionLoss(t *testing.T) {
	for _, ready := range []bool{false, true} {
		for _, loss := range []string{"source", "target"} {
			t.Run(loss+map[bool]string{false: "-before-ready", true: "-after-ready"}[ready], func(t *testing.T) {
				gate := make(chan struct{})
				p := dragPair(t, func(s *fakeSess) {
					if ready {
						s.bodyGate = gate
					} else {
						s.streamGate = gate
					}
				})
				p.startDrag(t, testFile(t, "disconnect.txt", []byte("pending")))
				if ready {
					p.ready(t)
				}
				if loss == "source" {
					p.out.Close()
				} else {
					p.in.Close()
				}
				p.assertFree(t)
				p.source.waitLog("drag cancelled")
				p.target.waitLog("drag cancelled")
			})
		}
	}
}

func TestTwoCoresDragCancellationPaths(t *testing.T) {
	for _, action := range []string{"return", "withdraw", "cancel", "takeover", "release-all", "source-shutdown", "target-shutdown"} {
		t.Run(action, func(t *testing.T) {
			gate := make(chan struct{})
			p := dragPair(t, func(s *fakeSess) { s.bodyGate = gate })
			p.startDrag(t, testFile(t, "cancel.txt", []byte("pending")))
			p.ready(t)
			switch action {
			case "return":
				p.target.clk.Advance(time.Second)
				p.source.plat.move(756, 491, -1000, 0)
			case "withdraw":
				pressHotkey(p.source.plat)
			case "cancel":
				// Manager routes its transfer ID back through normal input.
				p.out.Send(proto.Message{Type: proto.TXferCancel, XferID: currentDragID(t, p), Text: "test cancellation"})
			case "takeover":
				p.target.plat.button(platform.BtnRight, true)
			case "release-all":
				p.out.Send(proto.Message{Type: proto.TReleaseAll})
			case "source-shutdown":
				p.source.stop()
			case "target-shutdown":
				p.target.stop()
			}
			p.source.waitState(StateLocal)
			p.target.waitState(StateLocal)
			if p.source.plat.isGrabbed() || p.target.plat.anyDown() != "" || p.source.plat.anyDown() != "" {
				t.Fatal("input stuck after cancellation")
			}
			log := p.target.plat.callLog()
			if !strings.Contains(log, "CancelDrag btn(1,false)") {
				t.Fatalf("OS drag was not cancelled before releasing: %s", log)
			}
		})
	}
}

// Obtain the ID from the fake transport, without reading core-owned state.
// By DragReady the manager has already opened and delivered this stream.
func currentDragID(t *testing.T, p corePair) uint64 {
	t.Helper()
	// Filled by fake session OpenStream; protected by the session mutex.
	p.out.streamMu.Lock()
	defer p.out.streamMu.Unlock()
	return p.out.lastStreamID
}

func TestTwoCoresDragPlatformErrors(t *testing.T) {
	for _, failure := range []string{"begin", "cancel-local"} {
		t.Run(failure, func(t *testing.T) {
			p := dragPair(t, nil)
			if failure == "begin" {
				p.target.plat.mu.Lock()
				p.target.plat.dragBeginErr = errors.New("OS drag failed")
				p.target.plat.mu.Unlock()
			} else {
				p.source.plat.mu.Lock()
				p.source.plat.localDragErr = errors.New("local Escape failed")
				p.source.plat.mu.Unlock()
			}
			p.source.plat.mu.Lock()
			p.source.plat.dragPaths = []string{testFile(t, "error.txt", []byte("data"))}
			p.source.plat.mu.Unlock()
			p.source.plat.button(platform.BtnLeft, true)
			p.source.plat.move(1511, 491, 5, 0)
			p.source.waitLog("drag cancelled")
			p.assertFree(t)
		})
	}
}

func TestFilesDisabledPreventsDrags(t *testing.T) {
	for _, disabled := range []string{"source", "target"} {
		t.Run(disabled, func(t *testing.T) {
			sourceCfg, targetCfg := macConfig(), winConfig()
			if disabled == "source" {
				sourceCfg.Files = false
			} else {
				targetCfg.Files = false
			}
			p := startSharingPair(t, sourceCfg, targetCfg, nil)
			p.source.plat.mu.Lock()
			p.source.plat.dragPaths = []string{testFile(t, "disabled.txt", []byte("data"))}
			p.source.plat.mu.Unlock()
			p.source.plat.button(platform.BtnLeft, true)
			p.source.plat.move(1511, 491, 5, 0)
			if disabled == "source" {
				p.source.settle()
				if p.source.core.State() != StateLocal || p.source.plat.isGrabbed() {
					t.Fatal("Files=false crossed with a drag")
				}
				p.source.plat.mu.Lock()
				polls := p.source.plat.dragPolls
				p.source.plat.mu.Unlock()
				if polls != 0 {
					t.Fatalf("Files=false polled DraggedFiles %d times", polls)
				}
			} else {
				p.target.waitLog("file drag unavailable")
				p.assertFree(t)
			}
			p.target.plat.mu.Lock()
			begins := len(p.target.plat.dragBegins)
			p.target.plat.mu.Unlock()
			if begins != 0 {
				t.Fatal("Files=false started an OS drag")
			}
		})
	}
}

func TestDragPollingTickerLimitAndReset(t *testing.T) {
	h := macReady(t)
	path := testFile(t, "polled.txt", []byte("data"))
	h.plat.button(platform.BtnLeft, true)
	h.plat.move(1511, 491, 5, 0)
	h.settle()
	eventually(t, "drag ticker polled without input", func() bool {
		h.plat.mu.Lock()
		defer h.plat.mu.Unlock()
		return h.plat.dragPolls >= 2
	})
	h.clk.Advance(time.Second)
	h.plat.key(hidA, true)
	h.settle()
	h.plat.mu.Lock()
	polls := h.plat.dragPolls
	h.plat.dragPaths = []string{path}
	h.plat.mu.Unlock()
	for i := 0; i < 3; i++ {
		h.plat.move(1511, 491, 1, 0)
	}
	h.settle()
	h.plat.mu.Lock()
	after := h.plat.dragPolls
	h.plat.mu.Unlock()
	if after != polls || h.core.State() != StateLocal {
		t.Fatal("drag polling exceeded one second")
	}
	// A different button disqualifies the gesture. Returning to left-only
	// starts a fresh polling window on the button event, without motion.
	h.plat.button(platform.BtnRight, true)
	h.settle()
	h.plat.button(platform.BtnRight, false)
	h.waitState(StateControlling)
	h.expect(proto.TEnter)
	m := h.expect(proto.TDragStart)
	if m.XferID == 0 {
		t.Fatal("zero drag ID")
	}
}

func TestDragPollingScriptAndOnlyLeft(t *testing.T) {
	h := macReady(t)
	h.plat.mu.Lock()
	h.plat.dragScript = []dragReply{{ok: false}, {paths: []string{testFile(t, "delayed.txt", []byte("data"))}, ok: true}}
	h.plat.mu.Unlock()
	h.plat.button(platform.BtnRight, true)
	h.plat.button(platform.BtnLeft, true)
	h.plat.move(1511, 491, 5, 0)
	h.settle()
	h.plat.mu.Lock()
	polls := h.plat.dragPolls
	h.plat.mu.Unlock()
	if polls != 0 {
		t.Fatal("polled while another button was held")
	}
	h.plat.button(platform.BtnRight, false)
	h.waitState(StateControlling)
	h.expect(proto.TEnter)
	h.expect(proto.TDragStart)
	h.plat.button(platform.BtnLeft, false)
	if m := h.expect(proto.TButton); m.Down || m.Button != uint8(platform.BtnLeft) {
		t.Fatalf("drag release = %+v", m)
	}
}

func TestSharingDefaults(t *testing.T) {
	cfg := DefaultConfig()
	if !cfg.Files || !cfg.ClipboardSync || cfg.MaxTransfer != 2<<30 {
		t.Fatalf("defaults = %+v", cfg)
	}
	c := New(newFakePlat("darwin"), Config{})
	if c.cfg.MaxTransfer != 2<<30 || c.cfg.Files {
		t.Fatalf("zero Config = %+v", c.cfg)
	}
}

func TestClipboardSyncDisabled(t *testing.T) {
	p := dragPair(t, nil)
	p.source.plat.mu.Lock()
	p.source.plat.clip = "do not sync"
	p.source.plat.mu.Unlock()
	p.source.plat.move(1511, 491, 5, 0)
	p.target.waitState(StateControlled)
	p.target.settle()
	p.target.plat.mu.Lock()
	writes := append([]proto.ClipData(nil), p.target.plat.clipWrites...)
	p.target.plat.mu.Unlock()
	if len(writes) != 0 {
		t.Fatalf("disabled clipboard writes: %+v", writes)
	}
}

func TestDragAtEdgeBeforeFirstMove(t *testing.T) {
	h := macReady(t)
	h.plat.mu.Lock()
	h.plat.cursor = pt(1511, 491)
	h.plat.dragPaths = []string{testFile(t, "edge.txt", []byte("data"))}
	h.plat.mu.Unlock()
	h.plat.button(platform.BtnLeft, true)
	h.waitState(StateControlling)
	h.expect(proto.TEnter)
	h.expect(proto.TDragStart)
}

func TestDragStartRefusalNeverCrosses(t *testing.T) {
	h := macReady(t)
	// A manager can lose the session before core's Recv reports the loss.
	h.core.mgr.SetSession(nil)
	h.plat.mu.Lock()
	h.plat.dragPaths = []string{testFile(t, "refused.txt", []byte("data"))}
	h.plat.mu.Unlock()
	h.plat.button(platform.BtnLeft, true)
	h.plat.move(1511, 491, 5, 0)
	h.waitLog("share: no live session")
	h.settle()
	if h.core.State() != StateLocal || h.plat.isGrabbed() || h.plat.anyDown() != "" {
		t.Fatal("StartDrag refusal left input captured")
	}
	h.expectNone()
	if strings.Contains(h.plat.callLog(), "CancelLocalDrag") {
		t.Fatal("StartDrag refusal cancelled the original local drag")
	}
}

func TestTwoCoresDragTransferErrors(t *testing.T) {
	for _, failure := range []string{"source-limit", "target-limit", "missing-file", "stream-error"} {
		t.Run(failure, func(t *testing.T) {
			sourceCfg, targetCfg := macConfig(), winConfig()
			if failure == "source-limit" {
				sourceCfg.MaxTransfer = 1
			}
			if failure == "target-limit" {
				targetCfg.MaxTransfer = 1
			}
			gate := make(chan struct{})
			p := startSharingPair(t, sourceCfg, targetCfg, func(s *fakeSess) {
				if failure == "stream-error" {
					s.bodyGate = gate
				}
			})
			path := testFile(t, "failure.txt", []byte("file body"))
			if failure == "missing-file" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			p.source.plat.mu.Lock()
			p.source.plat.dragPaths = []string{path}
			p.source.plat.mu.Unlock()
			p.source.plat.button(platform.BtnLeft, true)
			p.source.plat.move(1511, 491, 5, 0)
			if failure == "stream-error" {
				p.ready(t)
				p.out.streamMu.Lock()
				stream := p.out.lastStream
				p.out.streamMu.Unlock()
				if err := stream.Close(); err != nil {
					t.Fatal(err)
				}
			}
			p.target.waitLog("drag cancelled")
			p.assertFree(t)
		})
	}
}

// The target side of Escape on its own: a forwarded Escape during a
// cross-machine drag cancels the OS drag and hands input back. (In
// TestTwoCoresDragEscape the transfer cancellation can win the race.)
func TestForwardedEscapeCancelsTargetDrag(t *testing.T) {
	h := winReady(t, winConfig())
	h.peer.Send(proto.Message{Type: proto.TEnter, Frac: 0.5})
	h.waitState(StateControlled)
	h.peer.Send(proto.Message{Type: proto.TDragStart, XferID: 7})
	h.settle()
	h.peer.Send(proto.Message{Type: proto.TKey, HID: hidEscape, Down: true})
	h.waitLog("drag cancelled: Escape")
	h.waitState(StateLocal)
	if !strings.Contains(h.plat.callLog(), "CancelDrag") {
		t.Fatal("forwarded Escape did not cancel the OS drag")
	}
	if len(h.plat.injected()) != 0 {
		t.Fatalf("Escape was injected: %v", h.plat.injected())
	}
}

// The source side of Escape on its own: Escape during a file drag is
// forwarded to the peer before the source abandons the drag, so the target
// cancels on the key even when the transfer cancellation is slower.
func TestSourceForwardsEscapeDuringDrag(t *testing.T) {
	h := macReady(t)
	h.plat.mu.Lock()
	h.plat.dragScript = []dragReply{{paths: []string{testFile(t, "esc.txt", []byte("data"))}, ok: true}}
	h.plat.mu.Unlock()
	h.plat.button(platform.BtnLeft, true)
	h.plat.move(1511, 491, 5, 0)
	h.waitState(StateControlling)
	h.expect(proto.TEnter)
	h.expect(proto.TDragStart)
	h.plat.key(hidEscape, true)
	if m := h.expect(proto.TKey); m.HID != hidEscape || !m.Down {
		t.Fatalf("first message after Escape = %+v, want Escape down", m)
	}
	h.waitLog("drag cancelled: Escape")
	h.waitState(StateLocal)
}
