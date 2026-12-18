package netlink

import (
	"bufio"
	"context"
	"crypto/rand"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RAIZ44/crossdesk/internal/proto"
)

const testPass = "correct horse battery"

// testTuning shortens every interval so the suite runs in seconds, and uses
// a cheap KDF (the iteration count does not affect protocol logic).
func testTuning() tuning {
	t := defaultTuning()
	t.listenAddr = "127.0.0.1:0"
	t.kdfIter = 1000
	t.pingInterval = 50 * time.Millisecond
	t.deadTimeout = 400 * time.Millisecond
	t.handshakeTimeout = time.Second
	t.helloTimeout = 500 * time.Millisecond
	t.writeStall = 400 * time.Millisecond
	t.dialTimeout = time.Second
	t.beaconInterval = 50 * time.Millisecond
	t.backoffMin = 20 * time.Millisecond
	t.backoffMax = 200 * time.Millisecond
	t.stableAfter = time.Second
	return t
}

// logBuf collects log lines; they are dumped only if the test fails (calling
// t.Logf from link goroutines after the test returns would panic).
type logBuf struct {
	mu    sync.Mutex
	lines []string
}

func (b *logBuf) logf(format string, args ...any) {
	b.mu.Lock()
	b.lines = append(b.lines, fmt.Sprintf(format, args...))
	b.mu.Unlock()
}

func (b *logBuf) contains(sub string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, l := range b.lines {
		if strings.Contains(l, sub) {
			return true
		}
	}
	return false
}

func (b *logBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Join(b.lines, "\n")
}

func startLink(t *testing.T, name string, cfg Config, tu tuning) (*Link, *logBuf) {
	t.Helper()
	lb := &logBuf{}
	if cfg.Passphrase == "" {
		cfg.Passphrase = testPass
	}
	cfg.Name = name
	cfg.Logf = lb.logf
	l, err := start(context.Background(), cfg, tu)
	if err != nil {
		t.Fatalf("start %s: %v", name, err)
	}
	t.Cleanup(func() {
		_ = l.Close()
		if t.Failed() {
			t.Logf("--- log of %s ---\n%s", name, lb)
		}
	})
	return l, lb
}

func addrOf(l *Link) string { return l.ln.Addr().String() }

func nextSession(t *testing.T, l *Link, timeout time.Duration) Session {
	t.Helper()
	select {
	case s := <-l.Sessions():
		return s
	case <-time.After(timeout):
		t.Fatalf("no session within %v", timeout)
		return nil
	}
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", timeout, what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitDone(t *testing.T, s Session, timeout time.Duration, what string) {
	t.Helper()
	select {
	case <-s.Done():
	case <-time.After(timeout):
		t.Fatalf("%s: session not closed within %v", what, timeout)
	}
}

func recvTimeout(t *testing.T, s Session, timeout time.Duration) proto.Message {
	t.Helper()
	type res struct {
		m   proto.Message
		err error
	}
	ch := make(chan res, 1)
	go func() {
		m, err := s.Recv()
		ch <- res{m, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("Recv: %v", r.err)
		}
		return r.m
	case <-time.After(timeout):
		t.Fatalf("Recv: nothing within %v", timeout)
		return proto.Message{}
	}
}

func randomID(t *testing.T) nodeID {
	var id nodeID
	if _, err := rand.Read(id[:]); err != nil {
		t.Fatal(err)
	}
	return id
}

// fakePeer is a hand-driven protocol peer: it completes a real handshake and
// then lets the test write arbitrary (possibly corrupted) frames.
type fakePeer struct {
	conn net.Conn
	br   *bufio.Reader
	hs   *hsResult
}

func dialFake(t *testing.T, addr, pass string) *fakePeer {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	master, err := deriveMaster(pass, testTuning().kdfIter)
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(c)
	hs, err := handshake(c, br, true, hsConfig{master: master, id: randomID(t), name: "fake", timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("fake handshake: %v", err)
	}
	return &fakePeer{conn: c, br: br, hs: hs}
}

func (f *fakePeer) frame(t *testing.T, kind byte, m *proto.Message) []byte {
	t.Helper()
	var p []byte
	if m != nil {
		p = proto.Marshal(*m)
	}
	b, err := f.hs.send.appendFrame(nil, kind, p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (f *fakePeer) write(t *testing.T, b []byte) {
	t.Helper()
	if _, err := f.conn.Write(b); err != nil {
		t.Fatalf("fake write: %v", err)
	}
}
