package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RAIZ44/crossdesk/internal/netlink"
	"github.com/RAIZ44/crossdesk/internal/platform"
	"github.com/RAIZ44/crossdesk/internal/proto"
)

// ---------------------------------------------------------------- fake platform

type injKey struct {
	HID  uint16
	Down bool
}

type fakePlat struct {
	os       string
	displays []platform.Rect

	mu               sync.Mutex
	h                platform.Handler
	cursor           platform.Point
	grabbed          bool
	park             platform.Point
	calls            []string
	keys             []injKey
	keysDown         map[uint16]bool
	btnsDown         map[platform.Button]bool
	btnLog           []string
	moves            []platform.Point
	warps            []platform.Point
	scrolls          [][2]float64
	clip             string
	clipSets         []string
	phys             map[uint16]bool // the OS's view of physical keys (IsKeyDown)
	grabErr          error           // returned by SetGrab(true, _) when set
	clipErr          error           // returned by SetClipboardText when set
	clipXf           func(string) string
	clipData         proto.ClipData
	clipSeq          uint64
	clipSeen         proto.ClipData
	clipWrites       []proto.ClipData
	dragScript       []dragReply
	dragPolls        int
	dragPaths        []string
	dragBegins       [][]string
	dragBeginErr     error
	dragCancelErr    error
	localDragErr     error
	dragCancels      int
	localDragCancels int
	secure           bool // SecureInputEnabled
	lost             bool // GrabLost: the platform ended the grab on its own
}

func newFakePlat(os string, displays ...platform.Rect) *fakePlat {
	return &fakePlat{os: os, displays: displays, keysDown: map[uint16]bool{}, btnsDown: map[platform.Button]bool{}, phys: map[uint16]bool{}}
}

func (f *fakePlat) record(s string) { f.calls = append(f.calls, s) }

func (f *fakePlat) OS() string { return f.os }
func (f *fakePlat) Displays() ([]platform.Rect, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]platform.Rect(nil), f.displays...), nil
}
func (f *fakePlat) setDisplays(d ...platform.Rect) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.displays = d
}
func (f *fakePlat) SecureInputEnabled() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.secure
}
func (f *fakePlat) GrabLost() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lost
}

// loseGrab simulates the Windows hook watchdog: the platform ungrabs by
// itself and the next SetGrab reports ErrInputHookLost.
func (f *fakePlat) loseGrab() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.grabbed = false
	f.lost = true
}

func (f *fakePlat) IsKeyDown(hid uint16) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.phys[hid]
}

// forgetKey makes the OS believe hid is up without delivering an event, like
// a key-up the capture hook never saw (Win+L, Ctrl+Alt+Del).
func (f *fakePlat) forgetKey(hid uint16) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.phys, hid)
}
func (f *fakePlat) CursorPos() (platform.Point, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cursor, nil
}
func (f *fakePlat) Start(h platform.Handler) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.h = h
	return nil
}
func (f *fakePlat) SetGrab(on bool, park platform.Point) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lost {
		f.lost = false
		f.grabbed = false
		f.record("grab(lost)")
		return platform.ErrInputHookLost
	}
	if on && f.grabErr != nil {
		f.record("grab(err)")
		return f.grabErr
	}
	f.grabbed = on
	if on {
		f.park = park
		f.cursor = park
	}
	f.record(fmt.Sprintf("grab(%v)", on))
	return nil
}
func (f *fakePlat) WarpCursor(p platform.Point) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cursor = p
	f.warps = append(f.warps, p)
	f.record(fmt.Sprintf("warp(%g,%g)", p.X, p.Y))
	return nil
}
func (f *fakePlat) MoveCursor(p platform.Point) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cursor = p
	f.moves = append(f.moves, p)
	return nil
}
func (f *fakePlat) InjectButton(b platform.Button, down bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.btnsDown[b] = down
	s := fmt.Sprintf("btn(%d,%v)", b, down)
	f.btnLog = append(f.btnLog, s)
	f.record(s)
	return nil
}
func (f *fakePlat) InjectScroll(dx, dy float64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scrolls = append(f.scrolls, [2]float64{dx, dy})
	return nil
}
func (f *fakePlat) InjectKey(hid uint16, down bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys = append(f.keys, injKey{hid, down})
	f.keysDown[hid] = down
	f.record(fmt.Sprintf("key(%#x,%v)", hid, down))
	return nil
}
func (f *fakePlat) ClipboardText() (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.clip, nil
}
func (f *fakePlat) SetClipboardText(s string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.clipErr != nil {
		return f.clipErr
	}
	if f.clipXf != nil {
		s = f.clipXf(s)
	}
	f.clip = s
	f.clipSets = append(f.clipSets, s)
	return nil
}

type dragReply struct {
	paths []string
	ok    bool
}

func cloneClip(c proto.ClipData) proto.ClipData {
	c.RTF = append([]byte(nil), c.RTF...)
	c.PNG = append([]byte(nil), c.PNG...)
	c.Files = append([]string(nil), c.Files...)
	return c
}

// Existing tests set clip under mu. Detect those changes as an OS sequence
// increment while keeping rich formats available to the new manager tests.
func (f *fakePlat) clipboardLocked() proto.ClipData {
	c := cloneClip(f.clipData)
	c.Text = f.clip
	if !reflect.DeepEqual(c, f.clipSeen) {
		f.clipSeq++
		f.clipSeen = cloneClip(c)
	}
	return c
}

func (f *fakePlat) ClipboardSeq() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clipboardLocked()
	return f.clipSeq
}
func (f *fakePlat) ReadClipboard() (proto.ClipData, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.clipboardLocked(), nil
}
func (f *fakePlat) WriteClipboard(c proto.ClipData) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("WriteClipboard")
	if f.clipErr != nil {
		return f.clipErr
	}
	c = cloneClip(c)
	if f.clipXf != nil {
		c.Text = f.clipXf(c.Text)
	}
	f.clipData, f.clip = c, c.Text
	f.clipSets = append(f.clipSets, c.Text)
	f.clipWrites = append(f.clipWrites, cloneClip(c))
	f.clipSeq++
	f.clipSeen = cloneClip(c)
	return nil
}
func (f *fakePlat) DraggedFiles() ([]string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dragPolls++
	if len(f.dragScript) != 0 {
		r := f.dragScript[0]
		f.dragScript = f.dragScript[1:]
		return append([]string(nil), r.paths...), r.ok
	}
	return append([]string(nil), f.dragPaths...), len(f.dragPaths) != 0
}
func (f *fakePlat) CancelLocalDrag() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.localDragCancels++
	f.record("CancelLocalDrag")
	return f.localDragErr
}
func (f *fakePlat) BeginDrag(paths []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dragBegins = append(f.dragBegins, append([]string(nil), paths...))
	f.btnsDown[platform.BtnLeft] = true
	f.record("BeginDrag")
	return f.dragBeginErr
}
func (f *fakePlat) CancelDrag() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dragCancels++
	f.btnsDown[platform.BtnLeft] = false
	f.record("CancelDrag")
	return f.dragCancelErr
}

func (f *fakePlat) Close() error { return nil }

// emit delivers a physical event through the installed handler.
func (f *fakePlat) emit(ev platform.Event) {
	f.mu.Lock()
	h := f.h
	f.mu.Unlock()
	if h == nil {
		panic("emit before Start")
	}
	h(ev)
}

func (f *fakePlat) move(x, y, dx, dy float64) {
	f.emit(platform.Event{Type: platform.EvMouseMove, X: x, Y: y, DX: dx, DY: dy})
}
func (f *fakePlat) key(hid uint16, down bool) {
	f.mu.Lock()
	if down {
		f.phys[hid] = true
	} else {
		delete(f.phys, hid)
	}
	f.mu.Unlock()
	f.emit(platform.Event{Type: platform.EvKey, HID: hid, Down: down})
}

// repeat emits an OS auto-repeat key-down of a held key.
func (f *fakePlat) repeat(hid uint16) {
	f.emit(platform.Event{Type: platform.EvKey, HID: hid, Down: true, Repeat: true})
}
func (f *fakePlat) button(b platform.Button, down bool) {
	f.emit(platform.Event{Type: platform.EvButton, Button: b, Down: down})
}

func (f *fakePlat) isGrabbed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.grabbed
}
func (f *fakePlat) cur() platform.Point {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cursor
}
func (f *fakePlat) callLog() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.calls, " ")
}
func (f *fakePlat) injected() []injKey {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]injKey(nil), f.keys...)
}

// anyDown reports keys/buttons the fake believes are currently injected down.
func (f *fakePlat) anyDown() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var s []string
	for k, d := range f.keysDown {
		if d {
			s = append(s, fmt.Sprintf("key %#x", k))
		}
	}
	for b, d := range f.btnsDown {
		if d {
			s = append(s, fmt.Sprintf("btn %d", b))
		}
	}
	return strings.Join(s, ",")
}

// ---------------------------------------------------------------- fake session

var errClosed = errors.New("fake session closed")

type fakeSess struct {
	gate         atomic.Pointer[chan struct{}]
	name         string
	in           chan proto.Message
	peer         *fakeSess
	done         chan struct{}
	once         sync.Once
	streams      chan netlink.Stream
	streamGate   <-chan struct{} // optional gate before the manifest
	bodyGate     <-chan struct{} // optional gate after the manifest
	streamMu     sync.Mutex
	lastStreamID uint64
	lastStream   netlink.Stream
}

// newPipe returns two connected in-memory session ends.
func newPipe(aName, bName string) (*fakeSess, *fakeSess) {
	a := &fakeSess{name: bName, in: make(chan proto.Message, 4096), done: make(chan struct{}), streams: make(chan netlink.Stream, 32)}
	b := &fakeSess{name: aName, in: make(chan proto.Message, 4096), done: make(chan struct{}), streams: make(chan netlink.Stream, 32)}
	a.peer, b.peer = b, a
	return a, b
}

// fakeStream uses independent io.Pipes for each direction. Gates let tests
// stop before DragReady or after placeholders, without delaying input messages.
type fakeStream struct {
	id           uint64
	r            *io.PipeReader
	w            *io.PipeWriter
	ctx          context.Context
	done         chan struct{}
	sessionDone  <-chan struct{}
	peerDone     <-chan struct{}
	once         sync.Once
	manifestGate <-chan struct{}
	bodyGate     <-chan struct{}
	writes       int
}

func (s *fakeStream) ID() uint64                 { return s.id }
func (s *fakeStream) Read(p []byte) (int, error) { return s.r.Read(p) }
func (s *fakeStream) wait(gate <-chan struct{}) error {
	if gate == nil {
		return nil
	}
	select {
	case <-gate:
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	case <-s.done:
		return errClosed
	case <-s.sessionDone:
		return errClosed
	case <-s.peerDone:
		return errClosed
	}
}
func (s *fakeStream) Write(p []byte) (int, error) {
	gate := s.manifestGate
	if s.writes >= 2 {
		gate = s.bodyGate
	}
	if err := s.wait(gate); err != nil {
		return 0, err
	}
	s.writes++
	return s.w.Write(p)
}
func (s *fakeStream) CloseWrite() error { return s.w.Close() }
func (s *fakeStream) Close() error {
	s.once.Do(func() {
		close(s.done)
		_ = s.r.CloseWithError(errClosed)
		_ = s.w.CloseWithError(errClosed)
	})
	return nil
}
func (s *fakeSess) OpenStream(ctx context.Context, id uint64) (netlink.Stream, error) {
	s.streamMu.Lock()
	s.lastStreamID = id
	s.streamMu.Unlock()
	ar, bw := io.Pipe()
	br, aw := io.Pipe()
	a := &fakeStream{id: id, r: ar, w: aw, ctx: ctx, done: make(chan struct{}), sessionDone: s.done, peerDone: s.peer.done, manifestGate: s.streamGate, bodyGate: s.bodyGate}
	b := &fakeStream{id: id, r: br, w: bw, ctx: ctx, done: make(chan struct{}), sessionDone: s.done, peerDone: s.peer.done}
	s.streamMu.Lock()
	s.lastStream = a
	s.streamMu.Unlock()
	select {
	case s.peer.streams <- b:
	case <-ctx.Done():
		a.Close()
		b.Close()
		return nil, ctx.Err()
	case <-s.done:
		a.Close()
		b.Close()
		return nil, errClosed
	case <-s.peer.done:
		a.Close()
		b.Close()
		return nil, errClosed
	}
	go func() {
		select {
		case <-s.done:
		case <-s.peer.done:
		case <-a.done:
		case <-b.done:
		}
		a.Close()
		b.Close()
	}()
	return a, nil
}
func (s *fakeSess) Streams() <-chan netlink.Stream { return s.streams }

func (s *fakeSess) Send(m proto.Message) error {
	// Round-trip through the real encoding so tests exercise it.
	m, err := proto.Unmarshal(proto.Marshal(m))
	if err != nil {
		return err
	}
	if g := s.gate.Load(); g != nil {
		<-*g // a stalled network: Send blocks until the test opens the gate
	}
	select {
	case <-s.done:
		return errClosed
	case <-s.peer.done:
		return errClosed
	default:
	}
	select {
	case s.peer.in <- m:
		return nil
	case <-s.done:
		return errClosed
	case <-s.peer.done:
		return errClosed
	}
}

func (s *fakeSess) Recv() (proto.Message, error) {
	select {
	case <-s.done:
		return proto.Message{}, errClosed
	case <-s.peer.done:
		return proto.Message{}, errClosed
	case m := <-s.in:
		return m, nil
	}
}

func (s *fakeSess) recvTimeout(d time.Duration) (proto.Message, bool) {
	select {
	case m := <-s.in:
		return m, true
	case <-time.After(d):
		return proto.Message{}, false
	}
}

func (s *fakeSess) Close() error {
	s.once.Do(func() { close(s.done) })
	return nil
}
func (s *fakeSess) Done() <-chan struct{} { return s.done }
func (s *fakeSess) PeerName() string      { return s.name }
func (s *fakeSess) RemoteAddr() string    { return "mem:" + s.name }

// kill ends both sides, like a lost connection.
func (s *fakeSess) kill() {
	s.Close()
	s.peer.Close()
}

func (s *fakeSess) isClosed() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// ---------------------------------------------------------------- fake clock

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Unix(1_700_000_000, 0)} }
func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// ---------------------------------------------------------------- harness

type harness struct {
	t     *testing.T
	core  *Core
	plat  *fakePlat
	clk   *fakeClock
	sess  chan netlink.Session
	peer  *fakeSess // the test's end of the current session
	mine  *fakeSess // the core's end
	logMu sync.Mutex
	logs  []string

	stopOnce sync.Once
	cancel   context.CancelFunc
	done     chan error
}

// stop cancels Run and waits for it to return (idempotent).
func (h *harness) stop() {
	h.stopOnce.Do(func() {
		h.cancel()
		select {
		case err := <-h.done:
			if err != nil {
				h.t.Errorf("Run returned %v", err)
			}
		case <-time.After(5 * time.Second):
			h.t.Error("Run did not return after cancel")
		}
	})
}

func (h *harness) logf(format string, args ...any) {
	h.logMu.Lock()
	h.logs = append(h.logs, fmt.Sprintf(format, args...))
	h.logMu.Unlock()
}

// collect drains every message the core sends to the peer on a goroutine
// (so a flood cannot fill the in-memory pipe) until the returned function is
// called, which waits for quiet and returns them in order.
func (h *harness) collect() func() []proto.Message {
	var (
		mu   sync.Mutex
		msgs []proto.Message
		stop = make(chan struct{})
		done = make(chan struct{})
	)
	peer := h.peer
	go func() {
		defer close(done)
		for {
			select {
			case m := <-peer.in:
				mu.Lock()
				msgs = append(msgs, m)
				mu.Unlock()
			case <-stop:
				for {
					m, ok := peer.recvTimeout(100 * time.Millisecond)
					if !ok {
						return
					}
					mu.Lock()
					msgs = append(msgs, m)
					mu.Unlock()
				}
			}
		}
	}()
	return func() []proto.Message {
		close(stop)
		<-done
		mu.Lock()
		defer mu.Unlock()
		return msgs
	}
}

// waitLog waits until a log line containing sub has been written (logging
// is asynchronous).
func (h *harness) waitLog(sub string) {
	h.t.Helper()
	eventually(h.t, "log "+sub, func() bool { return h.logContains(sub) > 0 })
}

func (h *harness) logContains(sub string) int {
	h.logMu.Lock()
	defer h.logMu.Unlock()
	n := 0
	for _, l := range h.logs {
		if strings.Contains(l, sub) {
			n++
		}
	}
	return n
}

// startCore runs a Core on plat with cfg until the test ends.
func startCore(t *testing.T, plat *fakePlat, cfg Config) *harness {
	t.Helper()
	h := &harness{t: t, plat: plat, clk: newFakeClock(), sess: make(chan netlink.Session, 4)}
	if cfg.Logf == nil {
		cfg.Logf = h.logf
	}
	h.core = New(plat, cfg)
	h.core.now = h.clk.Now
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel, h.done = cancel, make(chan error, 1)
	go func() { h.done <- h.core.Run(ctx, h.sess) }()
	t.Cleanup(h.stop)
	eventually(t, "capture started", func() bool {
		plat.mu.Lock()
		defer plat.mu.Unlock()
		return plat.h != nil
	})
	return h
}

// connect hands the core a new session and returns the test's end after
// consuming the core's Hello.
func (h *harness) connect() *fakeSess {
	h.t.Helper()
	mine, peer := newPipe("core", "peer")
	h.mine, h.peer = mine, peer
	h.sess <- mine
	m := h.expect(proto.THello)
	if m.Version != proto.Version {
		h.t.Fatalf("hello version %d", m.Version)
	}
	return peer
}

// hello sends the peer's Hello and waits until the core processed it.
func (h *harness) hello(os string, side proto.Side, screenH float64) {
	h.t.Helper()
	h.peer.Send(proto.Message{Type: proto.THello, Version: proto.Version, Name: "peer", OS: os, PeerSide: side, ScreenH: screenH})
	eventually(h.t, "peer hello processed", func() bool { return h.core.readyA.Load() })
}

// expect reads the next message from the core and checks its type.
func (h *harness) expect(typ proto.Type) proto.Message {
	h.t.Helper()
	m, ok := h.peer.recvTimeout(2 * time.Second)
	if !ok {
		h.t.Fatalf("timeout waiting for %s", typ)
	}
	if m.Type != typ {
		h.t.Fatalf("got %s %+v, want %s", m.Type, m, typ)
	}
	return m
}

// expectNone asserts the core sends nothing for a short while.
func (h *harness) expectNone() {
	h.t.Helper()
	if m, ok := h.peer.recvTimeout(50 * time.Millisecond); ok {
		h.t.Fatalf("unexpected message %s %+v", m.Type, m)
	}
}

func (h *harness) waitState(s State) {
	h.t.Helper()
	eventually(h.t, "state "+s.String(), func() bool { return h.core.State() == s })
}

// settle waits until every capture event emitted so far (and every message
// already received) has been processed by the core goroutine.
func (h *harness) settle() {
	h.t.Helper()
	reply := make(chan struct{})
	select {
	case h.core.flush <- reply:
	case <-time.After(3 * time.Second):
		h.t.Fatal("core not responding")
	}
	<-reply
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}
