// Package share orchestrates clipboard and file transfers without platform dependencies.
package share

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RAIZ44/crossdesk/internal/netlink"
	"github.com/RAIZ44/crossdesk/internal/proto"
	"github.com/RAIZ44/crossdesk/internal/xfer"
)

type Clipboard interface {
	ClipboardSeq() uint64
	ReadClipboard() (proto.ClipData, error)
	WriteClipboard(proto.ClipData) error
}

type Session interface {
	Send(proto.Message) error
	OpenStream(context.Context, uint64) (netlink.Stream, error)
	Streams() <-chan netlink.Stream
	Done() <-chan struct{}
}

type Config struct {
	Clipboard bool
	Files     bool
	MaxBytes  int64
	Root      string
	OS        string
	Logf      func(string, ...any)
}

type EventKind int

const (
	DragReady EventKind = iota + 1
	DragDone
)

type Event struct {
	Kind  EventKind
	ID    uint64
	Paths []string
	Err   error
}

// Manager's mailbox never waits for clipboard or stream I/O. One actor owns
// orchestration state; clipboard operations run serially on separate workers.
type Manager struct {
	cb             Clipboard
	cfg            Config
	mu             sync.Mutex
	queue          []command
	closed         bool
	visibleSession Session
	wake           chan struct{}
	done           chan struct{}
	events         chan Event
	rootErr        error
	disk           sync.RWMutex
	protectMu      sync.Mutex
	protected      map[string]bool
	clipIO         sync.Mutex
	clipVersion    atomic.Uint64
}

type command struct {
	kind     string
	session  Session
	message  proto.Message
	id       uint64
	paths    []string
	reason   string
	transfer *transfer
	manifest xfer.Manifest
	result   xfer.Result
	err      error
	ack      chan bool
	clip     proto.ClipData
	seq      uint64
	job      *clipJob
}

type transfer struct {
	id                  uint64
	incoming            bool
	purpose             xfer.Purpose
	ctx                 context.Context
	cancel              context.CancelFunc
	order               uint64
	clipVersion         uint64
	dir                 string
	paths               []string
	ready, done         bool
	err                 error
	readySent, doneSent bool
}

type clipJob struct {
	read     bool
	version  uint64
	clip     proto.ClipData
	dir      string
	seq      uint64 // clipboard sequence when an incoming stream started
	checkSeq bool
}

var errLocalClipboardChanged = errors.New("share: local clipboard changed during incoming transfer")

type state struct {
	m             *Manager
	session       Session
	ctx           context.Context
	cancel        context.CancelFunc
	transfers     map[uint64]*transfer
	expected      uint64
	hasExpected   bool
	order         uint64
	clipOrder     uint64
	version       uint64
	synced        uint64
	hasSynced     bool
	clipDir       string
	jobs          []*clipJob
	busy          bool
	readPending   bool
	readAgain     bool
	pendingEvents []Event
	cancelled     map[uint64]error
	initialized   bool
}

func New(cb Clipboard, cfg Config) *Manager {
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = 2 << 30
	}
	if cfg.OS == "" {
		cfg.OS = runtime.GOOS
	}
	var rootErr error
	if cfg.Root == "" {
		var cache string
		cache, rootErr = os.UserCacheDir()
		if rootErr == nil {
			cfg.Root = filepath.Join(cache, "Crossdesk", "incoming")
		}
	}
	if rootErr == nil {
		cfg.Root, rootErr = filepath.Abs(cfg.Root)
	}
	m := &Manager{cb: cb, cfg: cfg, rootErr: rootErr, wake: make(chan struct{}, 1), done: make(chan struct{}), events: make(chan Event, 32), protected: make(map[string]bool)}
	go m.run()
	return m
}

func (m *Manager) post(c command) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false
	}
	m.queue = append(m.queue, c)
	select {
	case m.wake <- struct{}{}:
	default:
	}
	return true
}

func (m *Manager) SetSession(s Session) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	m.visibleSession = s
	m.queue = append(m.queue, command{kind: "session", session: s})
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *Manager) UserLeft() { m.post(command{kind: "left"}) }

func (m *Manager) Handle(msg proto.Message) {
	if msg.Type != proto.TClipboard && msg.Type != proto.TXferCancel {
		return
	}
	msg.RTF = append([]byte(nil), msg.RTF...)
	m.post(command{kind: "message", message: msg})
}

func newID() (uint64, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 0, err
	}
	id := binary.LittleEndian.Uint64(b[:])
	if id == 0 {
		return newID()
	}
	return id, nil
}

func (m *Manager) StartDrag(paths []string) (uint64, error) {
	if !m.cfg.Files || len(paths) == 0 {
		return 0, errors.New("share: file dragging disabled or no paths")
	}
	id, err := newID()
	if err != nil {
		return 0, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.visibleSession == nil {
		return 0, errors.New("share: no live session")
	}
	select {
	case <-m.visibleSession.Done():
		return 0, errors.New("share: session lost")
	default:
	}
	m.queue = append(m.queue, command{kind: "drag", id: id, paths: append([]string(nil), paths...)})
	select {
	case m.wake <- struct{}{}:
	default:
	}
	return id, nil
}

func (m *Manager) ExpectDrag(id uint64) { m.post(command{kind: "expect", id: id}) }

func (m *Manager) Cancel(id uint64, reason string) {
	m.post(command{kind: "cancel", id: id, reason: reason})
}

func (m *Manager) Events() <-chan Event { return m.events }

// Close requests shutdown without waiting for a possibly blocked OS clipboard
// call. Active streams close immediately when the actor processes shutdown.
func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.closed {
		m.closed = true
		close(m.done)
	}
}

func (m *Manager) log(format string, args ...any) {
	if m.cfg.Logf != nil {
		m.cfg.Logf(format, args...)
	}
}

func (m *Manager) run() {
	s := &state{m: m, transfers: make(map[uint64]*transfer), cancelled: make(map[uint64]error)}
	// Startup pruning can touch disk; keep the actor responsive while it runs.
	// Receives wait for this initial prune before creating their bundle.
	pruned := make(chan struct{})
	go func() {
		m.disk.Lock()
		defer m.disk.Unlock()
		var protect []string
		readOK := true
		if m.cb != nil {
			m.clipIO.Lock()
			clip, err := m.cb.ReadClipboard()
			m.clipIO.Unlock()
			if err == nil {
				protect = clip.Files
			} else {
				readOK = false
				m.log("share: startup prune deferred; clipboard unavailable: %v", err)
			}
		}
		if m.rootErr == nil && readOK {
			for _, p := range protect {
				if dir := m.bundleFor(p); dir != "" {
					m.protect(dir)
					m.post(command{kind: "initialclip", reason: dir})
				}
			}
			if err := xfer.Prune(m.cfg.Root, 10, 24*time.Hour, protect...); err != nil {
				m.log("share: prune: %v", err)
			}
		}
		m.post(command{kind: "initialized"})
		close(pruned)
	}()
	defer close(m.events)
	defer func() {
		s.stopSession(errors.New("share: manager closed"))
		for _, job := range s.jobs {
			if job.dir != "" && job.dir != s.clipDir {
				m.discard(job.dir)
			}
		}
	}()
	for {
		var streams <-chan netlink.Stream
		var sessionDone <-chan struct{}
		if s.session != nil {
			streams, sessionDone = s.session.Streams(), s.session.Done()
		}
		var events chan Event
		var next Event
		if len(s.pendingEvents) != 0 {
			events, next = m.events, s.pendingEvents[0]
		}
		select {
		case <-m.done:
			return
		case <-m.wake:
			m.mu.Lock()
			queue := m.queue
			m.queue = nil
			m.mu.Unlock()
			for _, c := range queue {
				s.handle(c)
			}
			s.nextJob()
		case stream, ok := <-streams:
			if !ok {
				s.stopSession(errors.New("share: stream channel closed"))
				continue
			}
			if stream != nil {
				s.receive(stream, pruned)
			}
		case <-sessionDone:
			s.stopSession(errors.New("share: session lost"))
		case events <- next:
			s.pendingEvents[0] = Event{}
			s.pendingEvents = s.pendingEvents[1:]
		}
	}
}

func (s *state) handle(c command) {
	switch c.kind {
	case "initialized":
		s.initialized = true
	case "initialclip":
		if s.clipDir == "" {
			s.clipDir = c.reason
		}
	case "session":
		s.stopSession(errors.New("share: session replaced"))
		s.session = c.session
		if c.session != nil {
			s.ctx, s.cancel = context.WithCancel(context.Background())
		}
	case "left":
		if s.session != nil && s.m.cfg.Clipboard && s.m.cb != nil {
			if s.readPending {
				s.readAgain = true
				return
			}
			s.readPending = true
			s.jobs = append(s.jobs, &clipJob{read: true, version: s.version})
		}
	case "message":
		if c.message.Type == proto.TXferCancel {
			s.cancelID(c.message.XferID, errors.New("share: peer cancelled: "+c.message.Text), false)
		} else if s.session != nil && s.m.cfg.Clipboard && s.m.cb != nil {
			if len(c.message.Text)+len(c.message.HTML)+len(c.message.RTF) > proto.MaxText {
				s.m.log("share: oversized inline clipboard rejected")
				return
			}
			s.order++
			s.supersede(s.order, nil)
			s.jobs = append(s.jobs, &clipJob{version: s.version, clip: proto.ClipData{Text: c.message.Text, HTML: c.message.HTML, RTF: c.message.RTF}})
		}
	case "drag":
		if s.session == nil {
			return
		}
		if len(s.transfers) >= maxTransfers {
			s.sendMessage(proto.Message{Type: proto.TXferCancel, XferID: c.id, Text: "share: too many transfers"})
			return
		}
		t := s.makeTransfer(c.id, false, xfer.PurposeDrag)
		s.send(t, proto.ClipData{Files: c.paths})
	case "expect":
		if !s.m.cfg.Files || s.session == nil {
			return
		}
		if s.hasExpected && s.expected != c.id {
			s.cancelID(s.expected, errors.New("share: drag replaced"), true)
		}
		s.expected, s.hasExpected = c.id, true
		if err := s.cancelled[c.id]; err != nil {
			s.pendingEvents = append(s.pendingEvents, Event{Kind: DragDone, ID: c.id, Err: err})
			s.hasExpected = false
			return
		}
		if t := s.transfers[c.id]; t != nil {
			if t.purpose == xfer.PurposeClipboard {
				s.cancelID(t.id, errors.New("share: expected drag, received clipboard"), true)
				return
			}
			if t.purpose == 0 {
				t.purpose = xfer.PurposeDrag
			}
			s.dragEvents(t)
		}
	case "cancel":
		s.cancelID(c.id, errors.New("share: "+c.reason), true)
	case "manifest":
		t := c.transfer
		accept := s.transfers[t.id] == t && t.ctx.Err() == nil && c.manifest.ID == t.id
		if s.hasExpected && s.expected == t.id && c.manifest.Purpose != xfer.PurposeDrag {
			accept = false
		}
		if accept {
			t.purpose = c.manifest.Purpose
			if t.purpose == xfer.PurposeClipboard {
				accept = s.m.cfg.Clipboard && s.m.cb != nil && t.order >= s.clipOrder
				if accept {
					s.supersede(t.order, t)
					if !s.m.cfg.Files && (c.manifest.PNGSize != 0 || len(c.manifest.Entries) != 0) {
						// Keep text formats without receiving disabled file/image
						// data. Receive removes its empty placeholders on cancel.
						s.jobs = append(s.jobs, &clipJob{version: s.version, clip: proto.ClipData{Text: c.manifest.Text, HTML: c.manifest.HTML, RTF: c.manifest.RTF}, seq: c.seq, checkSeq: true})
						accept = false
					}
				}
			} else {
				accept = s.m.cfg.Files
			}
		}
		if accept {
			t.paths, t.dir, t.ready = c.paths, c.reason, true
			s.dragEvents(t)
		} else {
			s.fail(t, errors.New("share: rejected stream manifest"), true)
			t.cancel()
		}
		c.ack <- accept
	case "received":
		t := c.transfer
		accept := s.transfers[t.id] == t && t.ctx.Err() == nil
		if accept {
			t.done, t.err = true, c.err
			if c.err != nil {
				s.fail(t, c.err, true)
			} else if t.purpose == xfer.PurposeClipboard {
				clip := proto.ClipData{Text: c.result.Manifest.Text, HTML: c.result.Manifest.HTML, RTF: c.result.Manifest.RTF, PNG: c.result.PNG, Files: c.result.TopLevel}
				if !s.m.cfg.Files {
					clip.PNG, clip.Files = nil, nil
				}
				s.jobs = append(s.jobs, &clipJob{version: s.version, clip: clip, dir: c.result.Dir, seq: c.seq, checkSeq: true})
				delete(s.transfers, t.id)
			} else {
				s.dragEvents(t)
			}
			s.prune()
		}
		c.ack <- accept
	case "sent":
		t := c.transfer
		if s.transfers[t.id] == t {
			if c.err != nil {
				s.fail(t, c.err, true)
				if t.purpose == xfer.PurposeClipboard && t.clipVersion == s.version {
					s.hasSynced = false // a failed send must be retryable next crossing
				}
			}
			delete(s.transfers, t.id)
			t.cancel()
		}
	case "fallback":
		if s.transfers[c.transfer.id] == c.transfer && c.transfer.ctx.Err() == nil {
			delete(s.transfers, c.transfer.id)
			c.transfer.cancel()
			s.publish(c.clip)
		}
	case "clipboard":
		s.busy = false
		job := c.job
		if job.read {
			s.readPending = false
			defer func() {
				if s.readAgain && s.session != nil {
					s.readAgain = false
					s.readPending = true
					s.jobs = append(s.jobs, &clipJob{read: true, version: s.version})
				}
			}()
		}
		if c.err != nil {
			s.m.log("share: clipboard: %v", c.err)
			if job.dir != "" {
				s.m.discard(job.dir)
			}
			if errors.Is(c.err, errLocalClipboardChanged) {
				s.order++
				s.supersede(s.order, nil)
			}
			return
		}
		if !job.read {
			// Even a superseded write may have reached the OS. Protect it
			// until the next successful write replaces the clipboard paths.
			if s.clipDir != job.dir {
				s.m.unprotect(s.clipDir)
			}
			s.clipDir = job.dir
			s.synced, s.hasSynced = c.seq, true
			s.prune()
		} else if job.version == s.version && s.session != nil && (!s.hasSynced || s.synced != c.seq) {
			if s.clipDir != "" {
				stillUsed := false
				for _, name := range c.clip.Files {
					if s.m.bundleFor(name) == s.clipDir {
						stillUsed = true
					}
				}
				if !stillUsed {
					s.m.unprotect(s.clipDir)
					s.clipDir = ""
				}
			}
			s.synced, s.hasSynced = c.seq, true
			s.order++
			s.supersede(s.order, nil)
			s.publish(c.clip)
		}
	}
}

func (s *state) makeTransfer(id uint64, incoming bool, purpose xfer.Purpose) *transfer {
	s.order++
	ctx, cancel := context.WithCancel(s.ctx)
	t := &transfer{id: id, incoming: incoming, purpose: purpose, ctx: ctx, cancel: cancel, order: s.order, clipVersion: s.version}
	s.transfers[id] = t
	return t
}

func (s *state) supersede(order uint64, except *transfer) {
	s.version++
	s.m.clipVersion.Store(s.version)
	s.clipOrder = order
	for _, t := range s.transfers {
		if t != except && t.purpose == xfer.PurposeClipboard {
			s.cancelID(t.id, errors.New("share: clipboard superseded"), true)
		}
	}
}

func (s *state) stopSession(err error) {
	if s.cancel != nil {
		s.cancel()
	}
	for id := range s.transfers {
		s.cancelID(id, err, false)
	}
	if s.hasExpected {
		s.pendingEvents = append(s.pendingEvents, Event{Kind: DragDone, ID: s.expected, Err: err})
	}
	s.hasExpected = false
	s.session = nil
	s.cancelled = make(map[uint64]error)
	s.version++
	s.m.clipVersion.Store(s.version)
}

func (s *state) cancelID(id uint64, err error, tell bool) {
	if len(s.cancelled) >= maxTransfers*2 {
		for old := range s.cancelled {
			delete(s.cancelled, old)
			break
		}
	}
	s.cancelled[id] = err
	if t := s.transfers[id]; t != nil {
		if !t.incoming && t.purpose == xfer.PurposeClipboard && t.clipVersion == s.version {
			s.hasSynced = false
		}
		completed := t.done && t.err == nil
		t.cancel()
		t.done, t.err = true, err
		s.dragEvents(t)
		delete(s.transfers, id)
		if t.dir != "" {
			if completed {
				// Keep completed bundles under the normal retention policy:
				// an app may still be copying a previously dropped file.
				s.m.unprotect(t.dir)
				s.prune()
			} else {
				s.m.discard(t.dir)
			}
		}
	} else if s.hasExpected && s.expected == id {
		s.pendingEvents = append(s.pendingEvents, Event{Kind: DragDone, ID: id, Err: err})
	}
	if s.hasExpected && s.expected == id {
		s.hasExpected = false
	}
	if tell && s.session != nil {
		s.sendMessage(proto.Message{Type: proto.TXferCancel, XferID: id, Text: err.Error()})
	}
}

func (s *state) fail(t *transfer, err error, tell bool) {
	s.m.log("share: transfer %016x: %v", t.id, err)
	t.done, t.err = true, err
	s.dragEvents(t)
	if tell && s.session != nil {
		s.sendMessage(proto.Message{Type: proto.TXferCancel, XferID: t.id, Text: err.Error()})
	}
	// Keep failed drags until ExpectDrag arrives; streams and DragStart
	// travel independently and may be observed in either order.
	if !t.incoming || t.purpose == xfer.PurposeClipboard {
		delete(s.transfers, t.id)
	}
}

func (s *state) dragEvents(t *transfer) {
	if !t.incoming || t.purpose != xfer.PurposeDrag || !s.hasExpected || s.expected != t.id {
		return
	}
	if t.ready && !t.readySent && t.err == nil {
		t.readySent = true
		s.pendingEvents = append(s.pendingEvents, Event{Kind: DragReady, ID: t.id, Paths: append([]string(nil), t.paths...)})
	}
	if t.done && !t.doneSent {
		// The fixed API has no drop-completed acknowledgement. Preserve a
		// successful drag's bundle until Cancel, the next ExpectDrag, or
		// session loss, rather than pruning files an OS drag may still use.
		t.doneSent = true
		s.pendingEvents = append(s.pendingEvents, Event{Kind: DragDone, ID: t.id, Err: t.err})
	}
}

func (s *state) sendMessage(msg proto.Message) {
	if err := s.session.Send(msg); err != nil {
		if msg.Type == proto.TClipboard {
			s.hasSynced = false
		}
		s.m.log("share: send %s: %v", msg.Type, err)
	}
}

func inline(c proto.ClipData) bool {
	return len(c.PNG) == 0 && len(c.Files) == 0 && len(c.Text)+len(c.HTML)+len(c.RTF) <= proto.MaxText
}

func (s *state) publish(c proto.ClipData) {
	if !s.m.cfg.Files {
		c.PNG, c.Files = nil, nil
	}
	if inline(c) {
		s.sendMessage(proto.Message{Type: proto.TClipboard, Text: c.Text, HTML: c.HTML, RTF: c.RTF})
		return
	}
	id, err := newID()
	if err != nil {
		s.m.log("share: transfer ID: %v", err)
		return
	}
	t := s.makeTransfer(id, false, xfer.PurposeClipboard)
	s.send(t, c)
}

func (s *state) nextJob() {
	if s.busy || !s.initialized {
		return
	}
	for len(s.jobs) != 0 {
		job := s.jobs[0]
		s.jobs = s.jobs[1:]
		if job.version != s.version || s.session == nil {
			if job.read {
				s.readPending = false
				if s.readAgain && s.session != nil {
					s.readAgain = false
					s.readPending = true
					s.jobs = append(s.jobs, &clipJob{read: true, version: s.version})
				}
			}
			if job.dir != "" {
				s.m.discard(job.dir)
			}
			continue
		}
		s.busy = true
		ctx, synced, hasSynced := s.ctx, s.synced, s.hasSynced
		go func() {
			c := command{kind: "clipboard", job: job}
			s.m.clipIO.Lock()
			if c.err = ctx.Err(); c.err == nil {
				if job.read {
					c.seq = s.m.cb.ClipboardSeq()
					if !hasSynced || c.seq != synced {
						c.clip, c.err = s.m.cb.ReadClipboard()
						if c.err == nil && s.m.cb.ClipboardSeq() != c.seq {
							c.err = errors.New("clipboard changed while reading; retry on next crossing")
						}
						c.clip = cloneClip(c.clip)
					}
				} else {
					clip := cloneClip(job.clip)
					clip.Text, clip.HTML = normalize(clip.Text, s.m.cfg.OS), normalize(clip.HTML, s.m.cfg.OS)
					seq := s.m.cb.ClipboardSeq()
					if job.version != s.m.clipVersion.Load() || ctx.Err() != nil {
						c.err = errors.New("share: clipboard write superseded")
					} else if job.checkSeq && seq != job.seq && (!hasSynced || seq != synced) {
						c.err = errLocalClipboardChanged
					} else {
						c.err = s.m.cb.WriteClipboard(clip)
					}
					if c.err == nil {
						c.seq = s.m.cb.ClipboardSeq()
					}
				}
			}
			s.m.clipIO.Unlock()
			if !s.m.post(c) && job.dir != "" && c.err != nil {
				s.m.discard(job.dir)
			}
		}()
		return
	}
}

func cloneClip(c proto.ClipData) proto.ClipData {
	c.RTF = append([]byte(nil), c.RTF...)
	c.PNG = append([]byte(nil), c.PNG...)
	c.Files = append([]string(nil), c.Files...)
	return c
}

func normalize(text, targetOS string) string {
	if targetOS != "windows" && targetOS != "darwin" {
		return text
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	if targetOS == "windows" {
		text = strings.ReplaceAll(text, "\n", "\r\n")
	}
	return text
}

// prune runs outside the actor. Its snapshot protects active receives, pending
// clipboard writes, the current clipboard, and the current drag.
func (s *state) prune() {
	go s.m.diskPrune()
}

func (s *state) progress(id uint64) func(int64, int64) {
	last := time.Time{}
	return func(done, total int64) {
		if done == total || time.Since(last) >= time.Second {
			last = time.Now()
			s.m.log("share: transfer %016x: %d/%d bytes", id, done, total)
		}
	}
}
