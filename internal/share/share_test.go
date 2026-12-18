package share

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RAIZ44/crossdesk/internal/netlink"
	"github.com/RAIZ44/crossdesk/internal/proto"
	"github.com/RAIZ44/crossdesk/internal/xfer"
)

type fakeClipboard struct {
	mu       sync.Mutex
	seq      uint64
	data     proto.ClipData
	reads    int
	writes   chan proto.ClipData
	seqCalls chan struct{}
	readGate *gate
}

func newClipboard(c proto.ClipData) *fakeClipboard {
	return &fakeClipboard{seq: 1, data: cloneClip(c), writes: make(chan proto.ClipData, 64), seqCalls: make(chan struct{}, 64)}
}

func (c *fakeClipboard) ClipboardSeq() uint64 {
	c.mu.Lock()
	seq := c.seq
	c.mu.Unlock()
	select {
	case c.seqCalls <- struct{}{}:
	default:
	}
	return seq
}

func (c *fakeClipboard) ReadClipboard() (proto.ClipData, error) {
	c.mu.Lock()
	c.reads++
	block := c.readGate
	data := cloneClip(c.data)
	c.mu.Unlock()
	if block != nil {
		block.once.Do(func() { close(block.started) })
		<-block.release
	}
	return data, nil
}

func (c *fakeClipboard) WriteClipboard(data proto.ClipData) error {
	c.mu.Lock()
	c.data = cloneClip(data)
	c.seq++
	c.mu.Unlock()
	c.writes <- cloneClip(data)
	return nil
}

func (c *fakeClipboard) change(data proto.ClipData) {
	c.mu.Lock()
	c.data = cloneClip(data)
	c.seq++
	c.mu.Unlock()
}

type gate struct {
	started, release chan struct{}
	once             sync.Once
}

func newGate() *gate { return &gate{started: make(chan struct{}), release: make(chan struct{})} }

// Two pipes provide independent read and write halves. A shared abort closes
// all four ends; CloseWrite only closes the local outgoing writer.
type pipePair struct {
	once sync.Once
	done chan struct{}
	a, b *pipeStream
}
type pipeStream struct {
	id     uint64
	r      *io.PipeReader
	w      *io.PipeWriter
	pair   *pipePair
	gate   *gate
	ctx    context.Context
	writes int
}

func streamPair(id uint64, ctx context.Context, block *gate) (*pipeStream, *pipeStream) {
	ar, bw := io.Pipe()
	br, aw := io.Pipe()
	p := &pipePair{done: make(chan struct{})}
	a := &pipeStream{id: id, r: ar, w: aw, pair: p, gate: block, ctx: ctx}
	b := &pipeStream{id: id, r: br, w: bw, pair: p, ctx: context.Background()}
	p.a, p.b = a, b
	return a, b
}

func (s *pipeStream) ID() uint64                 { return s.id }
func (s *pipeStream) Read(p []byte) (int, error) { return s.r.Read(p) }
func (s *pipeStream) Write(p []byte) (int, error) {
	s.writes++
	if s.gate != nil && s.writes >= 3 && len(p) > 0 {
		s.gate.once.Do(func() { close(s.gate.started) })
		select {
		case <-s.gate.release:
		case <-s.pair.done:
			return 0, io.ErrClosedPipe
		case <-s.ctx.Done():
			return 0, s.ctx.Err()
		}
	}
	return s.w.Write(p)
}
func (s *pipeStream) CloseWrite() error { return s.w.Close() }
func (s *pipeStream) Close() error {
	s.pair.once.Do(func() {
		close(s.pair.done)
		s.pair.a.r.Close()
		s.pair.a.w.Close()
		s.pair.b.r.Close()
		s.pair.b.w.Close()
	})
	return nil
}

type sessionPair struct {
	once    sync.Once
	done    chan struct{}
	mu      sync.Mutex
	streams []*pipeStream
}
type fakeSession struct {
	pair     *sessionPair
	peer     *fakeSession
	streams  chan netlink.Stream
	messages chan proto.Message
	opened   chan *pipeStream
	mu       sync.Mutex
	sent     []proto.Message
	nextGate *gate
	opens    atomic.Int32
}

func sessions() (*fakeSession, *fakeSession) {
	p := &sessionPair{done: make(chan struct{})}
	a := &fakeSession{pair: p, streams: make(chan netlink.Stream, 128), messages: make(chan proto.Message, 128), opened: make(chan *pipeStream, 128)}
	b := &fakeSession{pair: p, streams: make(chan netlink.Stream, 128), messages: make(chan proto.Message, 128), opened: make(chan *pipeStream, 128)}
	a.peer, b.peer = b, a
	return a, b
}
func (s *fakeSession) Send(m proto.Message) error {
	select {
	case <-s.pair.done:
		return io.ErrClosedPipe
	default:
	}
	s.mu.Lock()
	s.sent = append(s.sent, m)
	s.mu.Unlock()
	select {
	case s.peer.messages <- m:
		return nil
	case <-s.pair.done:
		return io.ErrClosedPipe
	default:
		return errors.New("fake queue full")
	}
}
func (s *fakeSession) OpenStream(ctx context.Context, id uint64) (netlink.Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	block := s.nextGate
	s.nextGate = nil
	s.mu.Unlock()
	a, b := streamPair(id, ctx, block)
	s.pair.mu.Lock()
	s.pair.streams = append(s.pair.streams, a)
	s.pair.mu.Unlock()
	s.opens.Add(1)
	select {
	case s.peer.streams <- b:
		s.opened <- a
		return a, nil
	case <-s.pair.done:
		a.Close()
		return nil, io.ErrClosedPipe
	case <-ctx.Done():
		a.Close()
		return nil, ctx.Err()
	}
}
func (s *fakeSession) Streams() <-chan netlink.Stream { return s.streams }
func (s *fakeSession) Done() <-chan struct{}          { return s.pair.done }
func (s *fakeSession) Close() {
	s.pair.once.Do(func() {
		close(s.pair.done)
		s.pair.mu.Lock()
		defer s.pair.mu.Unlock()
		for _, stream := range s.pair.streams {
			stream.Close()
		}
	})
}
func (s *fakeSession) blockNext(g *gate) { s.mu.Lock(); s.nextGate = g; s.mu.Unlock() }
func (s *fakeSession) count(typ proto.Type) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, m := range s.sent {
		if m.Type == typ {
			n++
		}
	}
	return n
}

type harness struct {
	a, b   *Manager
	ca, cb *fakeClipboard
	sa, sb *fakeSession
	ra, rb string
}

func newHarness(t *testing.T, a, b proto.ClipData, modify func(*Config, *Config)) *harness {
	t.Helper()
	h := &harness{ca: newClipboard(a), cb: newClipboard(b), ra: t.TempDir(), rb: t.TempDir()}
	ac := Config{Clipboard: true, Files: true, Root: h.ra, OS: "darwin"}
	bc := Config{Clipboard: true, Files: true, Root: h.rb, OS: "windows"}
	if modify != nil {
		modify(&ac, &bc)
	}
	h.a, h.b = New(h.ca, ac), New(h.cb, bc)
	h.sa, h.sb = sessions()
	h.a.SetSession(h.sa)
	h.b.SetSession(h.sb)
	for _, route := range []struct {
		s *fakeSession
		m *Manager
	}{{h.sa, h.a}, {h.sb, h.b}} {
		go func(s *fakeSession, m *Manager) {
			for {
				select {
				case msg := <-s.messages:
					m.Handle(msg)
				case <-s.Done():
					return
				}
			}
		}(route.s, route.m)
	}
	t.Cleanup(func() { h.a.Close(); h.b.Close(); h.sa.Close() })
	eventually(t, func() bool {
		h.ca.mu.Lock()
		defer h.ca.mu.Unlock()
		h.cb.mu.Lock()
		defer h.cb.mu.Unlock()
		return h.ca.reads >= 1 && h.cb.reads >= 1
	})
	return h
}

func eventually(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition timed out")
}
func get[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("channel timed out")
		var zero T
		return zero
	}
}
func emptyRoot(root string) bool {
	items, err := os.ReadDir(root)
	return (err == nil || os.IsNotExist(err)) && len(items) == 0
}
func testFile(t *testing.T, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "file.txt")
	if err := os.WriteFile(p, data, 0o640); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestInlineNormalizationNoEchoAndUnchanged(t *testing.T) {
	h := newHarness(t, proto.ClipData{Text: "one\ntwo\r\nthree", HTML: "<p>one\ntwo</p>", RTF: []byte("rtf")}, proto.ClipData{}, nil)
	h.a.UserLeft()
	clip := get(t, h.cb.writes)
	if clip.Text != "one\r\ntwo\r\nthree" || clip.HTML != "<p>one\r\ntwo</p>" || string(clip.RTF) != "rtf" {
		t.Fatalf("normalized clipboard: %+v", clip)
	}
	for len(h.cb.seqCalls) > 0 {
		<-h.cb.seqCalls
	}
	h.b.UserLeft()
	get(t, h.cb.seqCalls)
	for len(h.ca.seqCalls) > 0 {
		<-h.ca.seqCalls
	}
	h.a.UserLeft()
	get(t, h.ca.seqCalls)
	time.Sleep(50 * time.Millisecond)
	if h.sb.count(proto.TClipboard) != 0 || h.sa.count(proto.TClipboard) != 1 || h.sa.opens.Load() != 0 {
		t.Fatal("echo, resend, or unexpected stream")
	}
	h.cb.change(proto.ClipData{Text: "win\r\ntext", HTML: "<p>\r\n</p>"})
	h.b.UserLeft()
	clip = get(t, h.ca.writes)
	if clip.Text != "win\ntext" || clip.HTML != "<p>\n</p>" {
		t.Fatalf("darwin normalization: %+v", clip)
	}
}

func TestBigTextUsesStreamIndependentOfBinaryLimit(t *testing.T) {
	text := strings.Repeat("x", proto.MaxText+1)
	h := newHarness(t, proto.ClipData{Text: text}, proto.ClipData{}, func(a, b *Config) { a.MaxBytes = 1; b.MaxBytes = 1 })
	h.a.UserLeft()
	if clip := get(t, h.cb.writes); clip.Text != text {
		t.Fatal("large text changed")
	}
	if h.sa.opens.Load() != 1 || h.sa.count(proto.TClipboard) != 0 {
		t.Fatal("large text not streamed")
	}
	select {
	case event := <-h.b.Events():
		t.Fatalf("clipboard event: %+v", event)
	default:
	}
}

func TestPNGAndFiles(t *testing.T) {
	content := bytes.Repeat([]byte("file"), 40000)
	file := testFile(t, content)
	png := []byte("test PNG representation")
	h := newHarness(t, proto.ClipData{Text: "files", HTML: "<b>files</b>", RTF: []byte("rtf"), PNG: png, Files: []string{file}}, proto.ClipData{}, nil)
	h.a.UserLeft()
	clip := get(t, h.cb.writes)
	if !bytes.Equal(clip.PNG, png) || len(clip.Files) != 1 || clip.Text != "files" || string(clip.RTF) != "rtf" {
		t.Fatalf("bad clipboard: %+v", clip)
	}
	got, err := os.ReadFile(clip.Files[0])
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("received file: %v", err)
	}
	if !strings.HasPrefix(clip.Files[0], h.rb+string(filepath.Separator)) {
		t.Fatal("file escaped receive root")
	}
	select {
	case event := <-h.b.Events():
		t.Fatalf("clipboard event: %+v", event)
	default:
	}
	for len(h.cb.seqCalls) > 0 {
		<-h.cb.seqCalls
	}
	h.b.UserLeft()
	get(t, h.cb.seqCalls)
	time.Sleep(50 * time.Millisecond)
	if h.sb.opens.Load() != 0 || h.sb.count(proto.TClipboard) != 0 {
		t.Fatal("stream clipboard echoed")
	}
}

func TestLimitsAndDisabledFilesPreserveText(t *testing.T) {
	file := testFile(t, []byte("12345"))
	for _, disabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "limit", true: "disabled"}[disabled], func(t *testing.T) {
			h := newHarness(t, proto.ClipData{Text: "still sync", HTML: "<p>text</p>", RTF: []byte("rtf"), Files: []string{file}, PNG: []byte("123")}, proto.ClipData{}, func(a, b *Config) {
				a.MaxBytes = 7
				if disabled {
					a.Files = false
				}
			})
			h.a.UserLeft()
			clip := get(t, h.cb.writes)
			if clip.Text != "still sync" || clip.HTML != "<p>text</p>" || len(clip.Files) != 0 || len(clip.PNG) != 0 || h.sa.opens.Load() != 0 {
				t.Fatalf("limit fallback: %+v", clip)
			}
		})
	}
}

func TestReceiverWithFilesDisabled(t *testing.T) {
	h := newHarness(t, proto.ClipData{Text: "text survives", PNG: []byte("image"), Files: []string{testFile(t, []byte("file"))}}, proto.ClipData{}, func(a, b *Config) { b.Files = false })
	h.a.UserLeft()
	got := get(t, h.cb.writes)
	if got.Text != "text survives" || len(got.PNG) != 0 || len(got.Files) != 0 {
		t.Fatalf("disabled receiver: %+v", got)
	}
	eventually(t, func() bool { return emptyRoot(h.rb) })
}

func TestSupersedeIncomingWithLocalOrRemoteClipboard(t *testing.T) {
	for _, local := range []bool{true, false} {
		t.Run(map[bool]string{true: "local", false: "remote"}[local], func(t *testing.T) {
			file := testFile(t, bytes.Repeat([]byte("old"), 10000))
			h := newHarness(t, proto.ClipData{Text: "old", Files: []string{file}}, proto.ClipData{Text: "new local"}, nil)
			block := newGate()
			h.sa.blockNext(block)
			h.a.UserLeft()
			get(t, block.started)
			if local {
				h.b.UserLeft()
				if got := get(t, h.ca.writes); got.Text != "new local" {
					t.Fatalf("local supersede: %+v", got)
				}
			} else {
				h.ca.change(proto.ClipData{Text: "new remote"})
				h.a.UserLeft()
				if got := get(t, h.cb.writes); got.Text != "new remote" {
					t.Fatalf("remote supersede: %+v", got)
				}
			}
			eventually(t, func() bool { return emptyRoot(h.rb) })
			select {
			case got := <-h.cb.writes:
				t.Fatalf("superseded clipboard wrote: %+v", got)
			default:
			}
		})
	}
}

func TestNewerStreamSupersedesOlderStream(t *testing.T) {
	file := testFile(t, []byte("old file"))
	h := newHarness(t, proto.ClipData{Files: []string{file}}, proto.ClipData{}, nil)
	block := newGate()
	h.sa.blockNext(block)
	h.a.UserLeft()
	get(t, block.started)
	h.ca.change(proto.ClipData{Text: "new", PNG: []byte("new image")})
	h.a.UserLeft()
	if got := get(t, h.cb.writes); got.Text != "new" || string(got.PNG) != "new image" || len(got.Files) != 0 {
		t.Fatalf("new stream: %+v", got)
	}
}

func TestDragHappyAndStreamBeforeExpectation(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(map[bool]string{false: "expect first", true: "stream first"}[late], func(t *testing.T) {
			content := bytes.Repeat([]byte("drag"), 20000)
			h := newHarness(t, proto.ClipData{}, proto.ClipData{}, nil)
			file := testFile(t, content)
			block := newGate()
			h.sa.blockNext(block)
			id, err := h.a.StartDrag([]string{file})
			if err != nil {
				t.Fatal(err)
			}
			if !late {
				h.b.ExpectDrag(id)
			}
			get(t, block.started)
			if late {
				select {
				case event := <-h.b.Events():
					t.Fatalf("unexpected early event: %+v", event)
				default:
				}
				close(block.release)
				stream := get(t, h.sa.opened)
				get(t, stream.pair.done)
				h.b.ExpectDrag(id)
			}
			ready := get(t, h.b.Events())
			if ready.Kind != DragReady || ready.ID != id || len(ready.Paths) != 1 || ready.Err != nil {
				t.Fatalf("ready: %+v", ready)
			}
			if !late {
				info, err := os.Stat(ready.Paths[0])
				if err != nil || info.Size() != 0 {
					t.Fatalf("placeholder: %v %v", info, err)
				}
				close(block.release)
			}
			done := get(t, h.b.Events())
			if done.Kind != DragDone || done.ID != id || done.Err != nil {
				t.Fatalf("done: %+v", done)
			}
			got, err := os.ReadFile(ready.Paths[0])
			if err != nil || !bytes.Equal(got, content) {
				t.Fatalf("drag data: %v", err)
			}
		})
	}
}

func TestDragCancellationAndSessionLoss(t *testing.T) {
	for _, loss := range []bool{false, true} {
		t.Run(map[bool]string{false: "cancel", true: "session loss"}[loss], func(t *testing.T) {
			h := newHarness(t, proto.ClipData{}, proto.ClipData{}, nil)
			block := newGate()
			h.sa.blockNext(block)
			id, err := h.a.StartDrag([]string{testFile(t, bytes.Repeat([]byte("x"), 50000))})
			if err != nil {
				t.Fatal(err)
			}
			h.b.ExpectDrag(id)
			get(t, block.started)
			if ready := get(t, h.b.Events()); ready.Kind != DragReady {
				t.Fatalf("not ready: %+v", ready)
			}
			if loss {
				h.sa.Close()
			} else {
				h.b.Cancel(id, "test cancel")
			}
			done := get(t, h.b.Events())
			if done.Kind != DragDone || done.Err == nil || done.ID != id {
				t.Fatalf("cancel result: %+v", done)
			}
			eventually(t, func() bool { return emptyRoot(h.rb) })
			if !loss {
				eventually(t, func() bool { return h.sb.count(proto.TXferCancel) > 0 })
			}
		})
	}
}

func TestDragErrorBeforeExpect(t *testing.T) {
	h := newHarness(t, proto.ClipData{}, proto.ClipData{}, func(a, b *Config) { a.MaxBytes = 1 })
	id, err := h.a.StartDrag([]string{testFile(t, []byte("too big"))})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return h.sa.count(proto.TXferCancel) > 0 })
	h.b.ExpectDrag(id)
	done := get(t, h.b.Events())
	if done.Kind != DragDone || done.Err == nil || done.ID != id {
		t.Fatalf("late failure: %+v", done)
	}
}

func TestReceiverEnforcesLimit(t *testing.T) {
	h := newHarness(t, proto.ClipData{}, proto.ClipData{}, func(a, b *Config) { b.MaxBytes = 1 })
	id := uint64(123)
	h.b.ExpectDrag(id)
	stream, err := h.sa.OpenStream(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	file := testFile(t, []byte("too big"))
	entries, _, total, err := xfer.Plan([]string{file})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = xfer.Send(context.Background(), stream, xfer.Manifest{ID: id, Purpose: xfer.PurposeDrag, Entries: entries, TotalBytes: total}, nil, []string{file}, nil)
		stream.CloseWrite()
		stream.Close()
	}()
	done := get(t, h.b.Events())
	if done.Kind != DragDone || done.Err == nil {
		t.Fatalf("receiver accepted limit: %+v", done)
	}
	if !emptyRoot(h.rb) {
		t.Fatal("receiver wrote over-limit bundle")
	}
}

func TestNonblockingMethodsAndClose(t *testing.T) {
	h := newHarness(t, proto.ClipData{Text: "blocked"}, proto.ClipData{}, nil)
	block := newGate()
	h.ca.mu.Lock()
	h.ca.readGate = block
	h.ca.mu.Unlock()
	h.a.UserLeft()
	get(t, block.started)
	returned := make(chan struct{})
	go func() {
		h.a.UserLeft()
		h.a.Handle(proto.Message{Type: proto.TClipboard, Text: "peer"})
		h.a.ExpectDrag(9)
		h.a.Cancel(9, "cancel")
		h.a.SetSession(nil)
		h.a.Close()
		close(returned)
	}()
	get(t, returned)
	close(block.release)
	if _, err := h.a.StartDrag([]string{"file"}); err == nil {
		t.Fatal("drag after close succeeded")
	}
}

func TestCrossingWhileClipboardReadIsBusy(t *testing.T) {
	h := newHarness(t, proto.ClipData{Text: "old"}, proto.ClipData{}, nil)
	block := newGate()
	h.ca.mu.Lock()
	h.ca.readGate = block
	h.ca.mu.Unlock()
	h.a.UserLeft()
	get(t, block.started)
	h.ca.change(proto.ClipData{Text: "new"})
	h.a.UserLeft()
	close(block.release)
	if got := get(t, h.cb.writes); got.Text != "new" {
		t.Fatalf("lost newer crossing: %+v", got)
	}
}

func TestClipboardSessionLossAndDragAfterLoss(t *testing.T) {
	h := newHarness(t, proto.ClipData{Files: []string{testFile(t, []byte("pending"))}}, proto.ClipData{}, nil)
	block := newGate()
	h.sa.blockNext(block)
	h.a.UserLeft()
	get(t, block.started)
	h.sa.Close()
	eventually(t, func() bool { return emptyRoot(h.rb) })
	if _, err := h.a.StartDrag([]string{"file"}); err == nil {
		t.Fatal("drag after session loss succeeded")
	}
	select {
	case clip := <-h.cb.writes:
		t.Fatalf("partial clipboard written: %+v", clip)
	default:
	}
}

func TestStartupPruneProtectsClipboard(t *testing.T) {
	root := t.TempDir()
	var current string
	for _, name := range []string{"protected", "expired"} {
		dir := filepath.Join(root, name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(dir, "file")
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-48 * time.Hour)
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatal(err)
		}
		if name == "protected" {
			current = file
		}
	}
	cb := newClipboard(proto.ClipData{Files: []string{current}})
	m := New(cb, Config{Root: root, Clipboard: true, Files: true})
	t.Cleanup(m.Close)
	eventually(t, func() bool { _, err := os.Stat(filepath.Join(root, "expired")); return os.IsNotExist(err) })
	if _, err := os.Stat(current); err != nil {
		t.Fatalf("pruned clipboard bundle: %v", err)
	}
	a, _ := sessions()
	m.SetSession(a)
	t.Cleanup(a.Close)
	m.Handle(proto.Message{Type: proto.TClipboard, Text: "new text"})
	get(t, cb.writes)
	eventually(t, func() bool { _, err := os.Stat(current); return os.IsNotExist(err) })
}

func TestDefaultsAndDisabledDrag(t *testing.T) {
	m := New(nil, Config{Root: t.TempDir()})
	defer m.Close()
	if m.cfg.MaxBytes != 2<<30 || m.cfg.OS == "" {
		t.Fatalf("defaults: %+v", m.cfg)
	}
	if _, err := m.StartDrag([]string{"file"}); err == nil {
		t.Fatal("disabled drag accepted")
	}
	m.SetSession(nil)
	m.UserLeft()
	m.Handle(proto.Message{Type: proto.TMouseMove})
	m.ExpectDrag(1)
	m.Cancel(1, "no session")
}
