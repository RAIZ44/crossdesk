// Package core implements Crossdesk's screen geometry and the switching
// state machine. It is platform- and network-agnostic: it talks to the OS only
// through platform.Platform and to the peer only through netlink.Session, so
// it is fully testable with fakes.
//
// Concurrency: the platform capture Handler appends events to a single
// ordered queue and never blocks; one goroutine per session reads Recv into a
// channel; a single core goroutine (Run) owns all state and makes all platform
// calls except clipboard access, which runs on share.Manager workers.
// Logging goes through a non-blocking queue so the core goroutine never
// waits on log output.
package core

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RAIZ44/crossdesk/internal/netlink"
	"github.com/RAIZ44/crossdesk/internal/platform"
	"github.com/RAIZ44/crossdesk/internal/proto"
	"github.com/RAIZ44/crossdesk/internal/share"
)

// USB HID Keyboard-page usages core needs. Defined locally so core does not
// depend on package keymap.
const (
	hidEscape     = 0x29
	hidLeftCtrl   = 0xE0
	hidLeftShift  = 0xE1
	hidLeftAlt    = 0xE2
	hidLeftGUI    = 0xE3
	hidRightCtrl  = 0xE4
	hidRightShift = 0xE5
	hidRightAlt   = 0xE6
	hidRightGUI   = 0xE7
)

func isModifier(hid uint16) bool { return hid >= hidLeftCtrl && hid <= hidRightGUI }

const (
	// queueSoftMax: beyond this many pending capture events, a mouse move
	// (or scroll) is merged into an identical-type event at the tail of the
	// queue instead of being appended. Merging only with the tail never
	// reorders anything.
	queueSoftMax = 4096
	// queueHardMax: beyond this, events that cannot be merged are dropped
	// and the core releases the grab as soon as it catches up.
	queueHardMax = 16384

	netBuffer       = 512
	logBuffer       = 256
	logFlushWait    = 250 * time.Millisecond
	maxButton       = platform.BtnForward
	takeoverWindow  = 100 * time.Millisecond
	takeoverDist    = 4.0
	rearmCooldown   = 150 * time.Millisecond
	leaveGuardDist  = 8.0
	leaveGuardTime  = 150 * time.Millisecond
	displayRefresh  = 2 * time.Second
	pollInterval    = 250 * time.Millisecond
	minScaleRatio   = 0.05
	maxScaleRatio   = 20
	leaveTakeover   = -1.0
	hotkeyEntryFrac = 0.5
)

// Config configures a Core. Use DefaultConfig for the documented defaults:
// the zero value of a bool field cannot express "default true", so a zero
// Config has SwapCmdCtrl, ClipboardSync and Files disabled.
type Config struct {
	PeerSide proto.Side // where the peer is relative to me; SideNone = learn from the peer's Hello
	// Layout is the saved screen arrangement; nil = only PeerSide is known.
	// Its side takes precedence over PeerSide.
	Layout *proto.Layout
	// PinSide: PeerSide was forced for this run. Ignore arrangements that
	// put the peer on another side.
	PinSide       bool
	Speed         float64 // extra multiplier for incoming relative motion (<= 0 means 1)
	ScrollSpeed   float64 // multiplier for incoming scroll (<= 0 means 1)
	SwapCmdCtrl   bool    // swap Ctrl<->GUI at the receiver when exactly one side is darwin
	ClipboardSync bool    // sync clipboard on switch
	Files         bool    // include clipboard files/images and allow file drags
	MaxTransfer   int64   // bytes per clipboard/drag (<= 0 means 2 GiB)
	Name          string  // my name, sent in Hello
	// Logf receives log lines. It may block: the core calls it from a
	// separate goroutine and drops lines rather than wait.
	Logf func(string, ...any)
	// OnLayout reports an arrangement adopted from the peer, to be saved.
	// OnScreens reports the displays of both machines when they change.
	// The core calls both from its own goroutine: they must not block.
	OnLayout  func(proto.Layout)
	OnScreens func(Screens)
}

// DefaultConfig returns a Config with Speed 1, ScrollSpeed 1, SwapCmdCtrl and
// ClipboardSync and Files on, and a 2 GiB transfer limit.
func DefaultConfig() Config {
	return Config{Speed: 1, ScrollSpeed: 1, SwapCmdCtrl: true, ClipboardSync: true, Files: true, MaxTransfer: 2 << 30}
}

// State is the switching state.
type State uint32

const (
	// StateLocal: my cursor is mine, nothing grabbed.
	StateLocal State = iota
	// StateControlling: my input is grabbed and forwarded to the peer.
	StateControlling
	// StateControlled: the peer drives my cursor via injection.
	StateControlled
)

func (s State) String() string {
	switch s {
	case StateLocal:
		return "local"
	case StateControlling:
		return "controlling"
	case StateControlled:
		return "controlled"
	}
	return fmt.Sprintf("State(%d)", uint32(s))
}

type netMsg struct {
	gen uint64
	m   proto.Message
	err error
}

// session mirrors the fixed transport contract; core owns only this interface.
type session interface {
	Send(proto.Message) error
	Recv() (proto.Message, error)
	Close() error
	Done() <-chan struct{}
	PeerName() string
	RemoteAddr() string
	OpenStream(context.Context, uint64) (netlink.Stream, error)
	Streams() <-chan netlink.Stream
}

// keySet is a set of HID usages.
type keySet map[uint16]struct{}

func (s keySet) has(k uint16) bool { _, ok := s[k]; return ok }

// btnSet is a set of platform.Button values (index = button).
type btnSet [maxButton + 1]bool

func (b *btnSet) any() bool {
	for _, v := range b {
		if v {
			return true
		}
	}
	return false
}

func validButton(b platform.Button) bool { return b >= platform.BtnLeft && b <= maxButton }

// Core is the switching state machine. Create it with New and drive it with Run.
type Core struct {
	p   platform.Platform
	cfg Config
	now func() time.Time
	log *asyncLog

	// Capture path (written by the platform Handler on its capture thread).
	qMu       sync.Mutex
	q         []platform.Event // pending capture events, in arrival order
	qSpare    []platform.Event
	kick      chan struct{}
	qOverflow atomic.Bool
	dropped   atomic.Uint64
	stopped   atomic.Bool
	running   atomic.Bool
	stateA    atomic.Uint32
	readyA    atomic.Bool
	newLayout atomic.Pointer[proto.Layout] // from SetLayout, applied by poll

	netCh   chan netMsg
	runDone chan struct{}
	flush   chan chan struct{} // test barrier: drain queued input, then reply

	// Everything below is owned by the Run goroutine.
	state         State
	myOS          string
	displays      []platform.Rect
	displaysAt    time.Time
	dispWarned    bool
	grabErr       string // last SetGrab error logged (log each distinct error once)
	ungrabPending bool   // retry a failed ungrab independently of state transitions

	sess          session
	sessStop      chan struct{}
	gen           uint64
	sendErr       error
	helloH        float64 // ScreenH sent in my last Hello on this session
	peerHello     bool
	peerName      string
	peerOS        string
	peerH         float64
	peerScreens   []platform.Rect // empty when the peer's version doesn't send them
	peerPin       proto.Side      // the side the peer forces for its run, as it sees it
	peerPinLayout *proto.Layout   // the peer's arrangement while it forces a side
	layout        *proto.Layout
	side          proto.Side
	swap          bool
	badHello      bool

	physKeys keySet
	physBtns btnSet
	// chordTakeover: a key press on this machine just took it back from the
	// peer; the hotkey chord it belongs to must not then send us to the peer.
	chordTakeover bool

	// Controlling.
	fwdKeys     keySet // forwarded down to the peer, up not yet forwarded
	fwdBtns     btnSet
	heldKeys    keySet // physically down (and seen by the local OS) when the grab started, up not yet seen
	heldBtns    btnSet
	localUps    keySet // released during the grab; inject the up locally after ungrab
	localBtnUps btnSet

	// Controlled.
	v         platform.Point
	entry     platform.Point
	enteredAt time.Time
	leaveOK   bool // hysteresis passed: a push through the peer edge may leave
	scale     float64
	injKeys   keySet
	injBtns   btnSet
	toStart   time.Time
	toSum     float64
	enterLog  bool

	// Local edge trigger.
	armed      bool
	offSeen    bool // since returning, the cursor has been seen off the peer edge
	returnedAt time.Time
	lastPos    platform.Point
	lastValid  bool

	mgr         *share.Manager
	drag        dragState
	probeAt     time.Time
	probeActive bool
}

// New creates a Core using platform p. It does not touch p until Run.
func New(p platform.Platform, cfg Config) *Core {
	if !(cfg.Speed > 0) || math.IsInf(cfg.Speed, 0) {
		cfg.Speed = 1
	}
	if !(cfg.ScrollSpeed > 0) || math.IsInf(cfg.ScrollSpeed, 0) {
		cfg.ScrollSpeed = 1
	}
	if !validSide(cfg.PeerSide) {
		cfg.PeerSide = proto.SideNone
	}
	cfg.PinSide = cfg.PinSide && validSide(cfg.PeerSide)
	if cfg.Layout != nil && (!cfg.Layout.Valid() || (cfg.PinSide && cfg.Layout.Side != cfg.PeerSide)) {
		cfg.Layout = nil
	}
	if cfg.MaxTransfer <= 0 {
		cfg.MaxTransfer = 2 << 30
	}
	return &Core{
		p:        p,
		cfg:      cfg,
		layout:   cfg.Layout,
		now:      time.Now,
		log:      newAsyncLog(cfg.Logf, logBuffer),
		kick:     make(chan struct{}, 1),
		netCh:    make(chan netMsg, netBuffer),
		flush:    make(chan chan struct{}),
		physKeys: keySet{},
		fwdKeys:  keySet{},
		heldKeys: keySet{},
		localUps: keySet{},
		injKeys:  keySet{},
		armed:    true,
		scale:    1,
	}
}

// State returns the current switching state. Safe for concurrent use.
func (c *Core) State() State { return State(c.stateA.Load()) }

// Dropped returns how many captured events were dropped because the event
// queue was saturated (mouse moves and scrolls are merged rather than dropped
// while there is room; key and button events are only dropped when the queue
// is completely full, and the core then releases the grab).
func (c *Core) Dropped() uint64 { return c.dropped.Load() }

// logf queues a log line; it never blocks.
func (c *Core) logf(format string, args ...any) { c.log.printf(format, args...) }

// Run installs the capture hook and runs the state machine until ctx is
// cancelled. Each value received on sessions is a newly authenticated peer
// session; a new one replaces (closes) the current one. On return every
// injected key/button is released and input is ungrabbed. Run returns nil on
// cancellation and an error if capture could not be started.
func (c *Core) Run(ctx context.Context, sessions <-chan netlink.Session) error {
	if !c.running.CompareAndSwap(false, true) {
		return errors.New("core: Run called more than once")
	}
	c.log.start()
	c.myOS = c.p.OS()
	c.refreshDisplays()
	c.runDone = make(chan struct{})
	c.mgr = share.New(c.p, share.Config{
		Clipboard: c.cfg.ClipboardSync, Files: c.cfg.Files,
		MaxBytes: c.cfg.MaxTransfer, OS: c.myOS, Logf: c.logf,
	})
	defer c.mgr.Close()

	if err := c.p.Start(c.handle); err != nil {
		c.stopped.Store(true)
		close(c.runDone)
		c.log.close(logFlushWait)
		return fmt.Errorf("core: start capture: %w", err)
	}
	c.logf("core: running (%s, peer side %s)", c.myOS, c.mySide())
	defer func() {
		c.shutdown()
		close(c.runDone)
		c.log.close(logFlushWait)
	}()

	tick := time.NewTicker(pollInterval)
	defer tick.Stop()
	dragTick := time.NewTicker(dragPollInterval)
	defer dragTick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case s, ok := <-sessions:
			if !ok {
				sessions = nil
				continue
			}
			if s != nil {
				c.newSession(s)
			}
		case <-c.kick:
			c.drainInput()
		case m := <-c.netCh:
			c.onNet(m)
		case e := <-c.mgr.Events():
			c.onDragEvent(e)
		case <-dragTick.C:
			c.pollDragSource()
		case <-tick.C:
			c.poll()
		case reply := <-c.flush:
			c.drainQueued()
			close(reply)
		}
		c.checkSend()
	}
}

// poll runs periodically: refresh the display layout while Local (so a
// monitor change reaches the peer), and while Controlling give the input back
// if the platform reports that keyboard capture has gone blind (macOS Secure
// Event Input turned on after the grab: keystrokes would be typed into the
// Mac app instead of being forwarded).
func (c *Core) poll() {
	if c.ungrabPending {
		c.ungrabPending = c.p.SetGrab(false, platform.Point{}) != nil
	}
	if c.state == StateLocal {
		c.releaseInjected()
		c.releaseLocalUps()
	}
	c.pollDragTimeout()
	if l := c.newLayout.Swap(nil); l != nil {
		c.applyLayout(*l, false)
	}
	switch c.state {
	case StateLocal:
		c.maybeRefreshDisplays()
	case StateControlling:
		if r, ok := c.p.(platform.SecureInputReporter); ok && r.SecureInputEnabled() {
			c.logf("core: %v; returning to local input", platform.ErrSecureInput)
			pc := c.primaryCenter()
			c.exitControlling(&pc, true, "secure input")
			return
		}
		// The platform released the grab on its own (Windows: the hook
		// watchdog found the hooks blind). Local input is no longer
		// suppressed, so stop forwarding it and tell the peer to stand down.
		if r, ok := c.p.(platform.GrabLossReporter); ok && r.GrabLost() {
			c.exitControlling(nil, true, "input capture lost")
		}
	}
}

func (c *Core) checkSend() {
	if c.sendErr != nil && c.sess != nil {
		c.endSession(fmt.Sprintf("send failed: %v", c.sendErr))
	}
}

// handle is the platform Handler. It runs on the capture thread and must
// never block. Events go to one FIFO queue so their order is preserved: under
// load, a mouse move (scroll) is merged into a move (scroll) at the tail of
// the queue, which never reorders anything; key and button events are always
// appended until the queue is completely full.
func (c *Core) handle(ev platform.Event) {
	if c.stopped.Load() {
		return
	}
	c.qMu.Lock()
	n := len(c.q)
	switch {
	case n < queueSoftMax:
		c.q = append(c.q, ev)
	case mergeInto(&c.q[n-1], ev):
	case n < queueHardMax:
		c.q = append(c.q, ev)
	default:
		c.dropped.Add(1)
		c.qOverflow.Store(true)
	}
	c.qMu.Unlock()
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

// mergeInto merges ev into tail when both are mouse moves or both scrolls.
func mergeInto(tail *platform.Event, ev platform.Event) bool {
	if tail.Type != ev.Type {
		return false
	}
	switch ev.Type {
	case platform.EvMouseMove:
		tail.DX += ev.DX
		tail.DY += ev.DY
		tail.X, tail.Y = ev.X, ev.Y
		return true
	case platform.EvScroll:
		tail.DX += ev.DX
		tail.DY += ev.DY
		return true
	}
	return false
}

// drainInput processes every capture event queued so far, in order.
func (c *Core) drainInput() {
	c.qMu.Lock()
	batch := c.q
	c.q = c.qSpare[:0]
	c.qSpare = nil
	c.qMu.Unlock()
	for _, ev := range batch {
		c.onEvent(ev)
		c.checkSend()
	}
	clear(batch)
	c.qMu.Lock()
	if c.qSpare == nil {
		c.qSpare = batch[:0]
	}
	c.qMu.Unlock()
	if c.qOverflow.Swap(false) {
		c.onQueueOverflow()
	}
}

// onQueueOverflow: capture events were lost (the core was stalled for a
// long time). Forwarded key state can no longer be trusted, so give the user
// their machine back and resync what we can.
func (c *Core) onQueueOverflow() {
	c.logf("core: input queue overflowed (%d events dropped so far); releasing input", c.dropped.Load())
	if c.state == StateControlling {
		c.exitControlling(nil, true, "input queue overflow")
	} else if c.state == StateControlled {
		c.takeover("input queue overflow")
	}
	c.resyncKeys(0)
}

// drainQueued processes everything already queued (capture events and
// received messages) without blocking.
func (c *Core) drainQueued() {
	c.drainInput()
	for {
		select {
		case <-c.kick:
			c.drainInput()
		case m := <-c.netCh:
			c.onNet(m)
			c.checkSend()
		default:
			return
		}
	}
}

func (c *Core) setState(s State, why string) {
	if c.state == s {
		return
	}
	c.logf("core: %s -> %s (%s)", c.state, s, why)
	c.state = s
	c.stateA.Store(uint32(s))
}

// ---------------------------------------------------------------- displays

func (c *Core) refreshDisplays() {
	c.displaysAt = c.now()
	d, err := c.p.Displays()
	if err != nil || len(d) == 0 {
		if !c.dispWarned {
			c.dispWarned = true
			c.logf("core: cannot read display layout (err=%v, n=%d); edge switching disabled until it can", err, len(d))
		}
		return
	}
	valid := d[:0:0]
	for _, r := range d {
		if finite(r.MinX) && finite(r.MinY) && finite(r.MaxX) && finite(r.MaxY) && r.W() > 0 && r.H() > 0 {
			valid = append(valid, r)
		}
	}
	if len(valid) == 0 {
		return
	}
	c.dispWarned = false
	changed := !slices.Equal(c.displays, valid)
	c.displays = valid
	// Keep the peer's motion scale right after a monitor change: tell it my
	// new screen height (a repeated Hello) and rescale what I receive.
	if !changed {
		return
	}
	if c.sess != nil {
		if h := c.myScreenH(); h != c.helloH {
			c.logf("core: my primary display height is now %g; updating the peer", h)
		}
		c.sendHello()
		c.scale = c.moveScale()
	}
	c.reportScreens()
}

func (c *Core) maybeRefreshDisplays() {
	if c.now().Sub(c.displaysAt) >= displayRefresh {
		c.refreshDisplays()
	}
}

func (c *Core) myScreenH() float64 {
	if len(c.displays) == 0 {
		return 0
	}
	return c.displays[primaryIndex(c.displays)].H()
}

func (c *Core) primaryCenter() platform.Point {
	if len(c.displays) == 0 {
		return platform.Point{}
	}
	return center(c.displays[primaryIndex(c.displays)])
}

// ---------------------------------------------------------------- sessions

func (c *Core) newSession(s session) {
	if c.sess != nil {
		c.endSession("replaced by a new session")
	}
	c.cancelDrag("new session", false)
	c.probeActive = false
	c.refreshDisplays() // before c.sess is set: the Hello below carries the result
	c.gen++
	c.sess = s
	c.mgr.SetSession(s)
	c.sendErr = nil
	c.sessStop = make(chan struct{})
	c.peerHello, c.badHello = false, false
	c.readyA.Store(false)
	c.peerName, c.peerOS, c.peerH = s.PeerName(), "", 0
	c.peerScreens, c.peerPin, c.peerPinLayout = nil, proto.SideNone, nil
	c.side = c.mySide()
	c.swap = false
	c.enterLog = false
	go c.readLoop(s, c.gen, c.sessStop, c.runDone)
	c.logf("core: session up with %q (%s)", s.PeerName(), s.RemoteAddr())
	c.sendHello()
}

func (c *Core) sendHello() {
	c.helloH = c.myScreenH()
	c.send(proto.Message{
		Type:     proto.THello,
		Version:  proto.Version,
		Name:     c.cfg.Name,
		OS:       c.myOS,
		PeerSide: c.mySide(),
		ScreenH:  c.helloH,
		Displays: toProto(c.displays),
		Layout:   c.layout,
		Pinned:   c.cfg.PinSide,
	})
}

func (c *Core) readLoop(s session, gen uint64, stop, runDone <-chan struct{}) {
	for {
		m, err := s.Recv()
		select {
		case c.netCh <- netMsg{gen: gen, m: m, err: err}:
		case <-stop:
			return
		case <-runDone:
			return
		}
		if err != nil {
			return
		}
	}
}

// endSession tears down the current session. Transition 7: release injected
// input, ungrab, go Local. The user must never lose their local mouse.
func (c *Core) endSession(reason string) {
	s := c.sess
	if s == nil {
		return
	}
	// Clear first so any send during cleanup is a no-op.
	c.sess = nil
	c.cancelDrag("session lost: "+reason, false)
	c.mgr.SetSession(nil)
	switch c.state {
	case StateControlling:
		c.exitControlling(nil, false, "session ended")
	case StateControlled:
		c.releaseInjected()
		c.returnToLocal("session ended")
	}
	close(c.sessStop)
	c.sessStop = nil
	_ = s.Close()
	c.gen++ // invalidate in-flight messages
	c.sendErr = nil
	c.peerHello = false
	c.readyA.Store(false)
	c.logf("core: session with %q down: %s", s.PeerName(), reason)
	c.reportScreens()
}

func (c *Core) send(m proto.Message) {
	if c.sess == nil || c.sendErr != nil {
		return
	}
	if err := c.sess.Send(m); err != nil {
		c.sendErr = err
	}
}

func (c *Core) canSwitch() bool {
	return c.sess != nil && c.sendErr == nil && !c.ungrabPending &&
		!c.localBtnUps.any() && len(c.localUps) == 0 && !c.injBtns.any() && len(c.injKeys) == 0 &&
		c.peerHello && validSide(c.side) && len(c.displays) > 0
}

func (c *Core) onNet(nm netMsg) {
	if nm.gen != c.gen || c.sess == nil {
		return
	}
	if nm.err != nil {
		c.endSession(fmt.Sprintf("receive: %v", nm.err))
		return
	}
	m := nm.m
	switch m.Type {
	case proto.THello:
		c.onHello(m)
	case proto.TEnter:
		c.onEnter(m.Frac)
	case proto.TLeave:
		c.onLeave(m.Frac)
	case proto.TMouseMove:
		c.onRemoteMove(m.DX, m.DY)
	case proto.TButton:
		c.onRemoteButton(platform.Button(m.Button), m.Down)
	case proto.TScroll:
		if c.state == StateControlled && finite(m.DX) && finite(m.DY) {
			_ = c.p.InjectScroll(m.DX*c.cfg.ScrollSpeed, m.DY*c.cfg.ScrollSpeed)
		}
	case proto.TKey:
		c.onRemoteKey(m.HID, m.Down)
	case proto.TClipboard:
		c.mgr.Handle(m)
	case proto.TXferCancel:
		c.mgr.Handle(m)
		if c.drag.id != 0 && c.drag.id == m.XferID {
			c.abortDrag("peer cancelled: "+m.Text, false)
		}
	case proto.TDragStart:
		c.onDragStart(m.XferID)
	case proto.TReleaseAll:
		c.cancelDrag("peer released input", true)
		c.releaseInjected()
		if c.injBtns.any() || len(c.injKeys) != 0 {
			c.takeover("peer release failed")
		}
	}
}

// onHello handles the peer's Hello. The peer repeats it whenever its screen
// height changes, so it must be idempotent and only log what changed.
func (c *Core) onHello(m proto.Message) {
	if m.Version != proto.Version {
		if !c.badHello {
			c.badHello = true
			c.logf("core: ERROR peer %q speaks protocol v%d, I speak v%d; switching disabled — run the same Crossdesk version on both machines", m.Name, m.Version, proto.Version)
		}
		return
	}
	first := !c.peerHello
	theirs := m.PeerSide
	if !validSide(theirs) {
		theirs = proto.SideNone
	}
	oldH, oldSide := c.peerH, c.side
	c.peerHello = true
	c.peerName, c.peerOS = m.Name, m.OS
	c.peerH = m.ScreenH
	c.peerScreens = fromProto(m.Displays)
	c.peerPin, c.peerPinLayout = proto.SideNone, nil
	if m.Pinned {
		c.peerPin = theirs
		if m.Layout != nil {
			l := m.Layout.Inverse()
			c.peerPinLayout = &l
		}
	}
	if m.Layout != nil {
		c.applyLayout(m.Layout.Inverse(), true)
	}
	mine := c.mySide()
	switch {
	case mine != proto.SideNone:
		c.side = mine
		// A current version is about to adopt my layout or forced side.
		syncing := len(c.peerScreens) > 0 && !m.Pinned && (c.layout != nil || c.cfg.PinSide)
		if first && !syncing && theirs != proto.SideNone && theirs != mine.Opposite() {
			c.logf("core: WARNING inconsistent layout: I say the peer is to my %s, the peer says I am to its %s (expected %s); using mine", mine, theirs, mine.Opposite())
		}
	case theirs != proto.SideNone:
		c.side = theirs.Opposite()
		if first || c.side != oldSide {
			c.logf("core: learned layout from peer: peer is to my %s", c.side)
		}
	default:
		c.side = proto.SideNone
		if first || oldSide != proto.SideNone {
			c.logf("core: ERROR neither machine knows where the other screen is; run crossdesk --arrange on one of them, or pass --peer-side (left|right|top|bottom). Switching is disabled.")
		}
	}
	c.swap = c.cfg.SwapCmdCtrl && ((c.myOS == "darwin") != (m.OS == "darwin"))
	c.scale = c.moveScale()
	c.readyA.Store(validSide(c.side))
	switch {
	case first:
		c.logf("core: peer %q os=%s screenH=%g side=%s swapCmdCtrl=%v scale=%.3f", m.Name, m.OS, m.ScreenH, c.side, c.swap, c.scale)
	case oldH != m.ScreenH:
		c.logf("core: peer screen height is now %g; motion scale %.3f", m.ScreenH, c.scale)
	}
	c.reportScreens()
}

// moveScale is the factor applied to incoming relative motion:
// Speed * myScreenH / peerScreenH, so moving the mouse across the same share
// of the screen feels the same on both machines. Guards against zero/NaN.
func (c *Core) moveScale() float64 {
	ratio := 1.0
	my := c.myScreenH()
	if finite(c.peerH) && c.peerH > 0 && finite(my) && my > 0 {
		ratio = my / c.peerH
	}
	ratio = math.Max(minScaleRatio, math.Min(maxScaleRatio, ratio))
	return c.cfg.Speed * ratio
}

// ---------------------------------------------------------------- local events

func (c *Core) onEvent(ev platform.Event) {
	switch ev.Type {
	case platform.EvMouseMove:
		c.onMove(ev)
	case platform.EvButton:
		c.onButton(ev)
	case platform.EvScroll:
		c.onScroll(ev)
	case platform.EvKey:
		c.onKey(ev)
	}
	c.pollDragSource()
}

func (c *Core) onMove(ev platform.Event) {
	if !finite(ev.DX) || !finite(ev.DY) || !finite(ev.X) || !finite(ev.Y) {
		return
	}
	switch c.state {
	case StateControlling:
		if ev.DX != 0 || ev.DY != 0 {
			c.send(proto.Message{Type: proto.TMouseMove, DX: ev.DX, DY: ev.DY})
		}
	case StateControlled:
		now := c.now()
		if now.Sub(c.toStart) > takeoverWindow {
			c.toStart, c.toSum = now, 0
		}
		c.toSum += math.Abs(ev.DX) + math.Abs(ev.DY)
		if c.toSum >= takeoverDist {
			c.takeover("local mouse moved")
		}
	case StateLocal:
		c.localMove(ev)
	}
}

// localMove implements the edge trigger (transition 1).
func (c *Core) localMove(ev platform.Event) {
	c.maybeRefreshDisplays()
	p := platform.Point{X: ev.X, Y: ev.Y}
	side := c.side
	frac, meets := c.crossing(p)
	on := validSide(side) && meets && OnEdge(c.displays, p, side)
	if !c.armed {
		// After returning, the cursor must have been seen off the peer edge
		// (at any time since; the return warp usually puts it there) and the
		// cooldown must have passed before it may cross again. Otherwise a
		// cursor left on the edge would bounce straight back, while one that
		// was pushed back against the edge within the cooldown would never
		// re-arm.
		if !validSide(side) || !onEdge(c.displays, p, side, 0) {
			c.offSeen = true
		}
		if c.offSeen && c.now().Sub(c.returnedAt) >= rearmCooldown {
			c.armed = true
		}
	}
	if on && c.armed && !c.physBtns.any() && c.canSwitch() {
		out := outwardDelta(side, ev.DX, ev.DY)
		// Windows may report zero motion while pinned at the edge, so also
		// accept a cursor that just arrived on the edge line from inside,
		// moving toward it (a move along the edge never counts).
		arrived := out == 0 && c.lastValid && !onEdge(c.displays, c.lastPos, side, 0) &&
			outwardSign(side)*(normalCoord(p, side)-normalCoord(c.lastPos, side)) > 0
		if out > 0 || arrived {
			c.lastValid = false
			c.enterPeer(p, frac, "edge", true, 0)
			return
		}
	}
	c.lastPos, c.lastValid = p, true
}

func (c *Core) onButton(ev platform.Event) {
	b := ev.Button
	if !validButton(b) {
		return
	}
	c.physBtns[b] = ev.Down
	switch c.state {
	case StateControlled:
		c.takeover("local button")
	case StateControlling:
		if ev.Down {
			c.fwdBtns[b] = true
			c.send(proto.Message{Type: proto.TButton, Button: uint8(b), Down: true})
		} else if c.fwdBtns[b] {
			if b == platform.BtnLeft && c.drag.source {
				c.heldBtns[b] = false
				c.localBtnUps[b] = true
			}
			c.fwdBtns[b] = false
			c.send(proto.Message{Type: proto.TButton, Button: uint8(b), Down: false})
		} else if c.heldBtns[b] {
			c.heldBtns[b] = false
			c.localBtnUps[b] = true
		}
	}
}

func (c *Core) onScroll(ev platform.Event) {
	if !finite(ev.DX) || !finite(ev.DY) || (ev.DX == 0 && ev.DY == 0) {
		return
	}
	switch c.state {
	case StateControlling:
		c.send(proto.Message{Type: proto.TScroll, DX: ev.DX, DY: ev.DY})
	case StateControlled:
		c.takeover("local scroll")
	}
}

func (c *Core) hotkeyModsDown() bool {
	k := c.physKeys
	return (k.has(hidLeftCtrl) || k.has(hidRightCtrl)) &&
		(k.has(hidLeftAlt) || k.has(hidRightAlt)) &&
		(k.has(hidLeftShift) || k.has(hidRightShift))
}

func (c *Core) anyHotkeyModDown() bool {
	for _, m := range [...]uint16{hidLeftCtrl, hidRightCtrl, hidLeftAlt, hidRightAlt, hidLeftShift, hidRightShift} {
		if c.physKeys.has(m) {
			return true
		}
	}
	return false
}

// resyncKeys drops tracked physical keys the OS says are not down (their
// up was never delivered, e.g. Win+L or Ctrl+Alt+Del on Windows, Secure Event
// Input on macOS). The OS view is only meaningful while input is not
// grabbed. except is the key being processed right now, whose OS state may
// not be updated yet.
func (c *Core) resyncKeys(except uint16) {
	if c.state == StateControlling {
		return
	}
	for k := range c.physKeys {
		if k != except && !c.p.IsKeyDown(k) {
			delete(c.physKeys, k)
		}
	}
}

// hotkeyChord reports whether Escape (k) completes Ctrl+Alt+Shift+Escape,
// checking the modifiers against the OS first when possible so a stale
// modifier cannot fire the hotkey.
func (c *Core) hotkeyChord(k uint16) bool {
	if !c.hotkeyModsDown() {
		return false
	}
	if c.state != StateControlling {
		c.resyncKeys(k)
		return c.hotkeyModsDown()
	}
	return true
}

func (c *Core) onKey(ev platform.Event) {
	k := ev.HID
	if k == 0 {
		return
	}
	if ev.Down {
		c.physKeys[k] = struct{}{}
	} else {
		delete(c.physKeys, k)
	}

	if c.state == StateControlled {
		c.takeover("local key")
		c.chordTakeover = true
	}

	if ev.Down && !ev.Repeat && k == hidEscape && c.hotkeyChord(k) {
		// Ctrl+Alt+Shift+Escape. Escape itself is never forwarded; its
		// up (and the modifiers' ups) are handled by the grab bookkeeping
		// below: after leaving Controlling nothing is forwarded, and when
		// entering via the hotkey all four keys are "held at grab" so their
		// ups are injected locally instead of being forwarded.
		c.onHotkey()
		return
	}
	if !c.anyHotkeyModDown() {
		c.chordTakeover = false
	}

	if c.state != StateControlling {
		return
	}
	if ev.Down && k == hidEscape && c.drag.id != 0 {
		c.send(proto.Message{Type: proto.TKey, HID: hidEscape, Down: true})
		c.abortDrag("Escape", true)
		return
	}
	if ev.Down {
		if ev.Repeat {
			// OS auto-repeat of a held key: the receiving OS does not
			// repeat injected keys, so forward it — but only for a key
			// whose down we forwarded.
			if c.fwdKeys.has(k) {
				c.send(proto.Message{Type: proto.TKey, HID: k, Down: true})
			} else if !c.heldKeys.has(k) {
				// Held locally (repeating) but never seen going down: treat
				// it as held at grab so its up is injected locally.
				c.heldKeys[k] = struct{}{}
			}
			return
		}
		// A fresh press. If we still think the key is down, its up was
		// missed: complete the old press first.
		if c.fwdKeys.has(k) {
			c.send(proto.Message{Type: proto.TKey, HID: k, Down: false})
		}
		if c.heldKeys.has(k) {
			delete(c.heldKeys, k)
			c.localUps[k] = struct{}{}
		}
		c.fwdKeys[k] = struct{}{}
		c.send(proto.Message{Type: proto.TKey, HID: k, Down: true})
		return
	}
	if c.fwdKeys.has(k) {
		delete(c.fwdKeys, k)
		c.send(proto.Message{Type: proto.TKey, HID: k, Down: false})
	}
	if c.heldKeys.has(k) {
		// Pressed before the grab, released during it: the local OS saw the
		// down but its up was suppressed. Inject the up locally after ungrab.
		delete(c.heldKeys, k)
		c.localUps[k] = struct{}{}
	}
}

func (c *Core) onHotkey() {
	switch c.state {
	case StateControlling:
		pc := c.primaryCenter()
		c.exitControlling(&pc, true, "hotkey")
	case StateLocal:
		if c.chordTakeover {
			// Pressed on the machine the peer was controlling: the first key
			// of the chord already took it back. Stay here.
			c.chordTakeover = false
			c.logf("core: hotkey: took this machine back from the peer")
			return
		}
		if !c.canSwitch() {
			c.logf("core: hotkey ignored: no peer ready to switch to")
			return
		}
		pc := c.primaryCenter()
		c.enterPeer(pc, hotkeyEntryFrac, "hotkey", false, hidEscape)
	}
}

// ---------------------------------------------------------------- controlling

// enterPeer is transition 1 (Local -> Controlling). fwdMods: forward the
// modifiers held right now as downs after Enter (Shift-drag, Cmd held while
// crossing); false for the hotkey, whose own modifiers must never reach the
// peer. except: the key being processed, skipped by the key resync.
func (c *Core) enterPeer(edge platform.Point, frac float64, why string, fwdMods bool, except uint16) {
	c.enterPeerWithDrag(edge, frac, why, fwdMods, except, nil)
}

func (c *Core) enterPeerWithDrag(edge platform.Point, frac float64, why string, fwdMods bool, except uint16, paths []string) {
	c.resyncKeys(except)
	// Park at the centre of the display the cursor is on rather than on the
	// edge itself: on Windows, relative motion is derived from the parked
	// position, and a cursor pinned against the edge cannot report motion
	// beyond it. The cursor is hidden while grabbed, so the spot is invisible.
	park := edge
	if i := locate(c.displays, edge); i >= 0 {
		park = center(c.displays[i])
	}
	clear(c.heldKeys)
	for k := range c.physKeys {
		c.heldKeys[k] = struct{}{}
	}
	c.heldBtns = c.physBtns
	clear(c.fwdKeys)
	c.fwdBtns = btnSet{}
	clear(c.localUps)
	c.localBtnUps = btnSet{}

	err := c.p.SetGrab(true, park)
	if errors.Is(err, platform.ErrInputHookLost) {
		// A report about an earlier grab, not about this one: try again.
		c.logf("core: %v", err)
		err = c.p.SetGrab(true, park)
	}
	if err != nil {
		// E.g. macOS Secure Event Input or an elevated foreground window on
		// Windows: input would not be suppressed, so do not switch at all.
		if msg := err.Error(); msg != c.grabErr {
			c.grabErr = msg
			if errors.Is(err, platform.ErrSecureInput) || errors.Is(err, platform.ErrElevatedForeground) {
				c.logf("core: not switching to the peer: %v", err)
			} else {
				c.logf("core: cannot grab input (%v); staying local", err)
			}
		}
		c.ungrabPending = c.p.SetGrab(false, platform.Point{}) != nil
		clear(c.heldKeys)
		c.heldBtns = btnSet{}
		c.returnedAt, c.armed, c.offSeen = c.now(), false, false
		return
	}
	// StartDrag may refuse a dead session. Do this after grabbing but before
	// sending Enter so a refusal never crosses or leaves input grabbed.
	var dragID uint64
	if len(paths) != 0 {
		var err error
		dragID, err = c.mgr.StartDrag(paths)
		if err != nil {
			c.logf("core: drag cancelled: %v", err)
			c.exitControlling(nil, false, "cannot start drag")
			return
		}
		c.drag = dragState{id: dragID, source: true}
		c.fwdBtns[platform.BtnLeft] = true
	}
	c.grabErr = ""
	c.setState(StateControlling, fmt.Sprintf("%s, frac=%.3f", why, frac))
	c.send(proto.Message{Type: proto.TEnter, Frac: frac})
	if dragID != 0 {
		c.send(proto.Message{Type: proto.TDragStart, XferID: dragID})
		if err := c.p.CancelLocalDrag(); err != nil {
			c.abortDrag("cannot cancel local drag: "+err.Error(), true)
			return
		}
		c.logDrag(paths)
	}
	if fwdMods {
		// These stay in heldKeys too: the local OS saw them go down, so if
		// they are released during the grab the up is forwarded AND
		// injected locally after ungrab.
		for k := uint16(hidLeftCtrl); k <= hidRightGUI; k++ {
			if c.heldKeys.has(k) {
				c.fwdKeys[k] = struct{}{}
				c.send(proto.Message{Type: proto.TKey, HID: k, Down: true})
			}
		}
	}
	c.refreshDisplays()
	// The clipboard is read asynchronously and therefore always follows
	// Enter: input on the peer starts immediately.
	if c.cfg.ClipboardSync {
		c.mgr.UserLeft()
	}
}

// exitControlling is transitions 3 and 7 and the hotkey exit: release
// everything forwarded, ungrab, optionally warp, inject local key-ups for
// keys that were released during the grab. withdraw (hotkey, shutdown,
// overflow): also send ReleaseAll and Leave{-1} so the peer goes Local.
func (c *Core) exitControlling(warp *platform.Point, withdraw bool, why string) {
	c.cancelDrag(why, true)
	for pass := 0; pass < 2; pass++ {
		for k := range c.fwdKeys {
			if isModifier(k) == (pass == 1) {
				c.send(proto.Message{Type: proto.TKey, HID: k, Down: false})
			}
		}
	}
	clear(c.fwdKeys)
	for b := range c.fwdBtns {
		if c.fwdBtns[b] {
			c.send(proto.Message{Type: proto.TButton, Button: uint8(b), Down: false})
		}
	}
	c.fwdBtns = btnSet{}
	if withdraw {
		c.send(proto.Message{Type: proto.TReleaseAll})
		c.send(proto.Message{Type: proto.TLeave, Frac: leaveTakeover})
	}
	c.ungrabPending = false
	if err := c.p.SetGrab(false, platform.Point{}); err != nil {
		if errors.Is(err, platform.ErrInputHookLost) {
			// Not a failure of this ungrab: the platform had already
			// released the grab on its own.
			c.logf("core: %v", err)
		} else {
			c.ungrabPending = true
			c.logf("core: ungrab failed: %v", err)
		}
	}
	if warp != nil {
		if err := c.p.WarpCursor(*warp); err != nil {
			c.logf("core: warp failed: %v", err)
		}
	}
	c.releaseLocalUps()
	// Keys still in heldKeys are still physically held and the local OS saw
	// their downs, so their physical ups (no longer suppressed) release them.
	clear(c.heldKeys)
	c.heldBtns = btnSet{}
	c.returnToLocal(why)
}

func (c *Core) releaseLocalUps() {
	for b := range c.localBtnUps {
		if c.localBtnUps[b] {
			if err := c.p.InjectButton(platform.Button(b), false); err == nil {
				c.localBtnUps[b] = false
			}
		}
	}
	for pass := 0; pass < 2; pass++ {
		for k := range c.localUps {
			if isModifier(k) == (pass == 1) {
				if err := c.p.InjectKey(k, false); err == nil {
					delete(c.localUps, k)
				}
			}
		}
	}
}

func (c *Core) returnToLocal(why string) {
	c.probeActive = false
	c.armed = false
	c.offSeen = false
	if p, err := c.p.CursorPos(); err == nil && validSide(c.side) && !onEdge(c.displays, p, c.side, 0) {
		c.offSeen = true
	}
	c.returnedAt = c.now()
	c.lastValid = false
	c.setState(StateLocal, why)
}

// onLeave: transition 3 (Controlling -> Local), or, while Controlled, the
// controller withdrew (hotkey/shutdown): go Local and, as the side the user
// is leaving, sync the clipboard back.
func (c *Core) onLeave(frac float64) {
	switch c.state {
	case StateControlling:
		c.refreshDisplays()
		if frac < 0 {
			c.exitControlling(nil, false, "peer user took over")
			return
		}
		pt := EntryPoint(c.displays, c.side, frac)
		c.exitControlling(&pt, false, fmt.Sprintf("returned at frac=%.3f", frac))
	case StateControlled:
		c.cancelDrag("peer withdrew", true)
		c.releaseInjected()
		c.returnToLocal("peer withdrew")
		c.refreshDisplays()
		if c.cfg.ClipboardSync {
			c.mgr.UserLeft()
		}
	}
}

// ---------------------------------------------------------------- controlled

// onEnter: transition 4 (Local -> Controlled).
func (c *Core) onEnter(frac float64) {
	if c.state == StateControlling {
		// Both users crossed at the same moment. Tell the peer to stand
		// down; it does the same to us, so both end up Local and nobody is
		// left controlling a machine that is also controlling it.
		c.send(proto.Message{Type: proto.TLeave, Frac: leaveTakeover})
		c.logf("core: simultaneous crossing; both sides return to local")
		return
	}
	if !c.peerHello || !validSide(c.side) || len(c.displays) == 0 {
		if !c.enterLog {
			c.enterLog = true
			c.logf("core: ignoring peer Enter: layout unknown (hello=%v side=%s displays=%d)", c.peerHello, c.side, len(c.displays))
		}
		return
	}
	c.cancelDrag("peer entered again", true)
	c.releaseInjected()
	if c.injBtns.any() || len(c.injKeys) != 0 {
		c.send(proto.Message{Type: proto.TLeave, Frac: leaveTakeover})
		c.returnToLocal("cannot release previous input")
		return
	}
	c.refreshDisplays()
	pt := EntryPoint(c.displays, c.side, frac)
	if err := c.p.WarpCursor(pt); err != nil {
		c.logf("core: warp failed: %v", err)
	}
	c.v, c.entry = pt, pt
	c.enteredAt, c.leaveOK = c.now(), false
	c.scale = c.moveScale()
	c.toStart, c.toSum = c.now(), 0
	c.setState(StateControlled, fmt.Sprintf("peer entered at frac=%.3f", frac))
}

// onRemoteMove: transition 5.
func (c *Core) onRemoteMove(dx, dy float64) {
	if c.state != StateControlled || !finite(dx) || !finite(dy) || c.drag.dropPending {
		return
	}
	dx, dy = dx*c.scale, dy*c.scale
	q := platform.Point{X: c.v.X + dx, Y: c.v.Y + dy}
	if inAny(c.displays, q) {
		c.setVirtual(q)
		return
	}
	cl := Clamp(c.displays, q)
	if frac, meets := c.crossing(cl); meets && outwardDelta(c.side, dx, dy) > 0 && OnEdge(c.displays, cl, c.side) && c.mayLeave() {
		c.leaveToPeer(frac)
		return
	}
	if cl != c.v {
		c.setVirtual(cl)
	}
}

func (c *Core) setVirtual(p platform.Point) {
	c.v = p
	if !c.leaveOK && -outwardSign(c.side)*(normalCoord(p, c.side)-normalCoord(c.entry, c.side)) >= leaveGuardDist {
		c.leaveOK = true
	}
	_ = c.p.MoveCursor(p)
}

// mayLeave reports whether a push through the peer edge may hand the cursor
// back. Ordinary held-button gestures cannot cross (they would be dropped
// at the edge and the controller would get a stray button-up). File drags
// may return and are cancelled before releasing their injected button.
// After entering, the cursor must move leaveGuardDist away from the entry
// edge or wait leaveGuardTime (hysteresis against hand jitter).
func (c *Core) mayLeave() bool {
	buttons := c.injBtns
	if c.drag.id != 0 && !c.drag.source {
		// A cross-machine file drag may return to its source; ordinary
		// held-button gestures still cannot leave at the edge.
		buttons[platform.BtnLeft] = false
	}
	if buttons.any() {
		return false
	}
	if !c.leaveOK && c.now().Sub(c.enteredAt) >= leaveGuardTime {
		c.leaveOK = true
	}
	return c.leaveOK
}

func (c *Core) leaveToPeer(frac float64) {
	c.cancelDrag("cursor returned to source", true)
	c.send(proto.Message{Type: proto.TLeave, Frac: frac})
	c.releaseInjected()
	c.returnToLocal(fmt.Sprintf("left toward peer at frac=%.3f", frac))
	c.refreshDisplays()
	if c.cfg.ClipboardSync {
		c.mgr.UserLeft()
	}
}

// takeover: transition 6. Physical input is never suppressed on the
// controlled side; noticing it hands the machine back to its local user.
func (c *Core) takeover(why string) {
	if c.state != StateControlled {
		return
	}
	c.cancelDrag("local takeover: "+why, true)
	c.releaseInjected()
	c.send(proto.Message{Type: proto.TLeave, Frac: leaveTakeover})
	c.returnToLocal("takeover: " + why)
}

func (c *Core) swapKey(k uint16) uint16 {
	if !c.swap {
		return k
	}
	switch k {
	case hidLeftCtrl:
		return hidLeftGUI
	case hidLeftGUI:
		return hidLeftCtrl
	case hidRightCtrl:
		return hidRightGUI
	case hidRightGUI:
		return hidRightCtrl
	}
	return k
}

// onRemoteKey injects a forwarded key. A down for a key already injected
// down is the sender's OS auto-repeat; it is passed on as a down and the
// platform marks it as an auto-repeat.
func (c *Core) onRemoteKey(hid uint16, down bool) {
	if c.state != StateControlled || hid == 0 {
		return
	}
	if down && hid == hidEscape && c.drag.id != 0 {
		c.abortDrag("Escape", true)
		return
	}
	k := c.swapKey(hid)
	if down {
		c.injKeys[k] = struct{}{}
		_ = c.p.InjectKey(k, true)
		return
	}
	if c.injKeys.has(k) {
		if err := c.p.InjectKey(k, false); err == nil {
			delete(c.injKeys, k)
		} else {
			c.takeover("key release failed: " + err.Error())
		}
	}
}

func (c *Core) onRemoteButton(b platform.Button, down bool) {
	if c.state != StateControlled || !validButton(b) {
		return
	}
	if b == platform.BtnLeft && c.drag.id != 0 && !c.drag.source {
		if !down {
			if !c.drag.dropPending {
				c.drag.dropAt = c.now()
			}
			c.drag.dropPending = true
			if !c.drag.done {
				c.logf("core: waiting for transfer to finish before dropping…")
			}
			c.dropDrag()
		}
		return
	}
	if down {
		c.injBtns[b] = true
		_ = c.p.InjectButton(b, true)
		return
	}
	if c.injBtns[b] {
		if err := c.p.InjectButton(b, false); err == nil {
			c.injBtns[b] = false
		} else {
			c.takeover("button release failed: " + err.Error())
		}
	}
}

// releaseInjected releases every key and button we injected (non-modifier
// keys first so releasing a modifier never completes a shortcut).
func (c *Core) releaseInjected() {
	c.cancelDrag("input released", true)
	for b := range c.injBtns {
		if c.injBtns[b] {
			if err := c.p.InjectButton(platform.Button(b), false); err == nil {
				c.injBtns[b] = false
			} else {
				c.logf("core: release button %d: %v", b, err)
			}
		}
	}
	for pass := 0; pass < 2; pass++ {
		for k := range c.injKeys {
			if isModifier(k) == (pass == 1) {
				if err := c.p.InjectKey(k, false); err == nil {
					delete(c.injKeys, k)
				} else {
					c.logf("core: release key %d: %v", k, err)
				}
			}
		}
	}
}

// ---------------------------------------------------------------- shutdown

func (c *Core) shutdown() {
	c.stopped.Store(true)
	switch c.state {
	case StateControlling:
		c.exitControlling(nil, true, "shutting down")
	case StateControlled:
		c.releaseInjected()
		c.send(proto.Message{Type: proto.TLeave, Frac: leaveTakeover})
		c.returnToLocal("shutting down")
	}
	c.endSession("shutting down")
	// Belt and braces: whatever happened, leave the local input usable.
	c.releaseInjected()
	_ = c.p.SetGrab(false, platform.Point{})
	if n := c.dropped.Load(); n > 0 {
		c.logf("core: %d input events were dropped under load", n)
	}
}
