package share

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/RAIZ44/crossdesk/internal/proto"
	"github.com/RAIZ44/crossdesk/internal/xfer"
)

func TestLocalCopyDuringStreamWithoutCrossingWins(t *testing.T) {
	h := newHarness(t, proto.ClipData{Text: "old remote", Files: []string{testFile(t, bytes.Repeat([]byte("file"), 1000))}}, proto.ClipData{}, nil)
	block := newGate()
	h.sa.blockNext(block)
	h.a.UserLeft()
	get(t, block.started)
	h.cb.change(proto.ClipData{Text: "new local"})
	// There is deliberately no UserLeft here: copying while the peer drives
	// this machine must still supersede the old incoming clipboard.
	close(block.release)
	eventually(t, func() bool { return emptyRoot(h.rb) })
	h.cb.mu.Lock()
	got := h.cb.data.Text
	h.cb.mu.Unlock()
	if got != "new local" {
		t.Fatalf("incoming stream overwrote local copy: %q", got)
	}
	select {
	case clip := <-h.cb.writes:
		t.Fatalf("stale incoming clipboard written: %+v", clip)
	default:
	}
	h.b.UserLeft()
	if clip := get(t, h.ca.writes); clip.Text != "new local" {
		t.Fatalf("local copy did not sync on next crossing: %+v", clip)
	}
}

func TestDiscardPreservesBundleInstalledByFailedWrite(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "bundle")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("retained"), 0o600); err != nil {
		t.Fatal(err)
	}
	cb := newClipboard(proto.ClipData{Files: []string{file}})
	m := &Manager{cb: cb, cfg: Config{Root: root}, protected: make(map[string]bool)}
	m.protect(dir)
	m.discard(dir)
	eventually(t, func() bool {
		cb.mu.Lock()
		defer cb.mu.Unlock()
		return cb.reads > 0
	})
	m.disk.Lock() // wait until cleanup has finished its clipboard check
	m.disk.Unlock()
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
	m.diskPrune()
	if data, err := os.ReadFile(file); err != nil || string(data) != "retained" {
		t.Fatalf("clipboard bundle removed: %q %v", data, err)
	}
}

func TestCancelledStreamCannotRestart(t *testing.T) {
	a, _ := sessions()
	defer a.Close()
	m := &Manager{cfg: Config{Root: t.TempDir()}}
	s := &state{m: m, session: a, transfers: make(map[uint64]*transfer), cancelled: make(map[uint64]error)}
	s.cancelID(7, errors.New("cancelled before stream"), false)
	out, in := streamPair(7, context.Background(), nil)
	s.receive(in, nil)
	get(t, out.pair.done)
	if len(s.transfers) != 0 {
		t.Fatal("cancelled stream restarted a receive")
	}
}

func TestReceiveStallClosesBlockedRead(t *testing.T) {
	r, w := io.Pipe()
	defer w.Close()
	timer := time.AfterFunc(20*time.Millisecond, func() { _ = r.CloseWithError(errors.New("stalled")) })
	defer timer.Stop()
	reader := progressReader{r: r, timer: timer, timeout: time.Second}
	finished := make(chan error, 1)
	go func() {
		var b [1]byte
		_, err := reader.Read(b[:])
		finished <- err
	}()
	if err := get(t, finished); err == nil {
		t.Fatal("stalled read succeeded")
	}
}

func TestWriteSupersededWhileWaitingForClipboardLock(t *testing.T) {
	cb := newClipboard(proto.ClipData{Text: "local"})
	m := &Manager{cb: cb, wake: make(chan struct{}, 1), cfg: Config{Root: t.TempDir()}, protected: make(map[string]bool)}
	a, _ := sessions()
	defer a.Close()
	s := &state{m: m, session: a, ctx: context.Background(), initialized: true, transfers: make(map[uint64]*transfer)}
	s.jobs = []*clipJob{{clip: proto.ClipData{Text: "obsolete"}}}
	m.clipIO.Lock()
	s.nextJob() // worker starts but cannot write yet
	s.supersede(1, nil)
	m.clipIO.Unlock()
	eventually(t, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return len(m.queue) > 0
	})
	select {
	case clip := <-cb.writes:
		t.Fatalf("superseded worker still wrote clipboard: %+v", clip)
	default:
	}
}

func TestPriorReceivedWriteDoesNotRejectNewerStream(t *testing.T) {
	cb := newClipboard(proto.ClipData{Text: "prior received"})
	cb.change(proto.ClipData{Text: "prior received"})
	m := &Manager{cb: cb, wake: make(chan struct{}, 1), cfg: Config{Root: t.TempDir()}, protected: make(map[string]bool)}
	a, _ := sessions()
	defer a.Close()
	s := &state{m: m, session: a, ctx: context.Background(), initialized: true, version: 1, synced: 2, hasSynced: true}
	m.clipVersion.Store(1)
	// Stream began at seq=1. Our earlier received write advanced it to 2;
	// this is not a physical local copy and must not defeat the newer stream.
	s.jobs = []*clipJob{{version: 1, clip: proto.ClipData{Text: "newer stream"}, seq: 1, checkSeq: true}}
	s.nextJob()
	if clip := get(t, cb.writes); clip.Text != "newer stream" {
		t.Fatalf("newer stream was rejected: %+v", clip)
	}
}

func TestCancelledClipboardCanRetryWithoutAnotherLocalCopy(t *testing.T) {
	h := newHarness(t, proto.ClipData{PNG: []byte("image")}, proto.ClipData{}, nil)
	block := newGate()
	h.sa.blockNext(block)
	h.a.UserLeft()
	get(t, block.started)
	stream := get(t, h.sa.opened)
	// Receiver may reject because of disk space or another transient error.
	// The same clipboard must be retryable after that condition is resolved.
	h.a.Handle(proto.Message{Type: proto.TXferCancel, XferID: stream.ID(), Text: "disk full"})
	get(t, stream.pair.done)
	h.a.UserLeft()
	if clip := get(t, h.cb.writes); string(clip.PNG) != "image" {
		t.Fatalf("retry changed clipboard: %+v", clip)
	}
}

func TestSupersedeDoesNotMarkNewClipboardUnsynced(t *testing.T) {
	m := &Manager{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	t0 := &transfer{id: 1, purpose: xfer.PurposeClipboard, ctx: ctx, cancel: cancel, clipVersion: 1}
	s := &state{m: m, version: 1, hasSynced: true, transfers: map[uint64]*transfer{1: t0}, cancelled: make(map[uint64]error)}
	s.supersede(2, nil)
	if !s.hasSynced {
		t.Fatal("cancelling an older send marked the newer clipboard unsynced")
	}
}
