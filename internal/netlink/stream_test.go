package netlink

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Exercise the same end-to-end paths with real loopback sockets and with an
// in-memory network. The latter also works when a sandbox forbids TCP listeners.
func TestStreams(t *testing.T) {
	for _, memory := range []bool{true, false} {
		name := "tcp"
		if memory {
			name = "memory"
		}
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				name string
				run  func(*testing.T, bool)
			}{
				{"both-directions-and-fin", testStreamDirections},
				{"64-MiB-round-trip", testStreamChecksum},
				{"session-close", testStreamSessionClose},
				{"reconnect", testStreamReconnect},
				{"wrong-session-and-confirmation", testStreamRejection},
				{"replay", testStreamReplay},
				{"handshake-limiter", testStreamLimiter},
				{"cancel-open", testStreamCancelOpen},
				{"version-mismatch", testStreamVersionMismatch},
			} {
				t.Run(tc.name, func(t *testing.T) { tc.run(t, memory) })
			}
		})
	}
}

func streamLinks(t *testing.T, memory bool) (*Link, *Link, *session, *session) {
	t.Helper()
	ta, tb := testTuning(), testTuning()
	if memory {
		n := &streamTestNetwork{listeners: make(map[string]*streamTestListener)}
		ta.listener, tb.listener = n.listen(), n.listen()
		ta.dialContext, tb.dialContext = n.dial, n.dial
	}
	b, _ := startLink(t, "stream-b", Config{}, tb)
	a, _ := startLink(t, "stream-a", Config{Peer: addrOf(b)}, ta)
	sa := nextSession(t, a, 3*time.Second).(*session)
	sb := nextSession(t, b, 3*time.Second).(*session)
	if sa.peerPort != uint16(b.tcpPort()) || sb.peerPort != uint16(a.tcpPort()) {
		t.Fatalf("listen ports not exchanged: %d %d", sa.peerPort, sb.peerPort)
	}
	if sa.transcriptHash != sb.transcriptHash || sa.streamSecret != sb.streamSecret {
		t.Fatal("session stream material differs")
	}
	return a, b, sa, sb
}

func openTestStream(t *testing.T, s *session, id uint64) *stream {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	st, err := s.OpenStream(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st.(*stream)
}

func nextStream(t *testing.T, s Session, id uint64) *stream {
	t.Helper()
	select {
	case st := <-s.Streams():
		if st.ID() != id {
			t.Fatalf("stream ID = %d, want %d", st.ID(), id)
		}
		t.Cleanup(func() { _ = st.Close() })
		return st.(*stream)
	case <-time.After(3 * time.Second):
		t.Fatal("stream not delivered")
		return nil
	}
}

func testStreamDirections(t *testing.T, memory bool) {
	_, _, a, b := streamLinks(t, memory)
	for i, pair := range [][2]*session{{a, b}, {b, a}} {
		id := uint64(i + 1)
		out := openTestStream(t, pair[0], id)
		in := nextStream(t, pair[1], id)
		result := make(chan error, 1)
		go func() {
			_, err := out.Write([]byte("request"))
			if err == nil {
				err = out.CloseWrite()
			}
			result <- err
		}()
		p, err := io.ReadAll(in)
		if err != nil || string(p) != "request" {
			t.Fatalf("request %q: %v", p, err)
		}
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		if err := out.CloseWrite(); err != nil {
			t.Fatal("repeated CloseWrite:", err)
		}
		if n, err := out.Write([]byte("late")); n != 0 || err == nil {
			t.Fatal("Write after CloseWrite succeeded")
		}
		if n, err := in.Read(make([]byte, 1)); n != 0 || err != io.EOF {
			t.Fatalf("repeated EOF: %d %v", n, err)
		}
		if n, err := in.Read(nil); n != 0 || err != nil {
			t.Fatalf("empty read: %d %v", n, err)
		}
		go func() {
			_, err := in.Write([]byte("response"))
			if err == nil {
				err = in.CloseWrite()
			}
			result <- err
		}()
		p, err = io.ReadAll(out)
		if err != nil || string(p) != "response" {
			t.Fatalf("response %q: %v", p, err)
		}
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		if err := out.Close(); err != nil {
			t.Fatal(err)
		}
		if err := out.Close(); err != nil {
			t.Fatal("repeated Close:", err)
		}
	}
	exchange(t, a, b)
}

func testStreamChecksum(t *testing.T, memory bool) {
	_, _, a, b := streamLinks(t, memory)
	out := openTestStream(t, a, 77)
	in := nextStream(t, b, 77)
	// 1024 frames of exactly 64 KiB, with a deterministic checksum and no
	// 64 MiB allocation. Echo while sending to exercise full duplex operation.
	block := make([]byte, streamPayload)
	for i := range block {
		block[i] = byte(i*31 + i/251)
	}
	want := sha256.New()
	for range 1024 {
		_, _ = want.Write(block)
	}
	errorsCh := make(chan error, 3)
	go func() {
		_, err := io.Copy(in, in)
		if err == nil {
			err = in.CloseWrite()
		}
		errorsCh <- err
	}()
	go func() {
		for range 1024 {
			if _, err := out.Write(block); err != nil {
				errorsCh <- err
				return
			}
		}
		errorsCh <- out.CloseWrite()
	}()
	go func() {
		got := sha256.New()
		n, err := io.Copy(got, out)
		if err == nil && (n != 64<<20 || !bytes.Equal(got.Sum(nil), want.Sum(nil))) {
			err = fmt.Errorf("round trip: %d bytes, checksum %x, want %x", n, got.Sum(nil), want.Sum(nil))
		}
		errorsCh <- err
	}()
	for range 3 {
		select {
		case err := <-errorsCh:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("64 MiB round trip stalled")
		}
	}
	exchange(t, a, b)
}

func testStreamSessionClose(t *testing.T, memory bool) {
	_, _, a, b := streamLinks(t, memory)
	out := openTestStream(t, a, 1)
	in := nextStream(t, b, 1)
	readErr, writeErr := make(chan error, 1), make(chan error, 1)
	go func() { _, err := out.Read(make([]byte, 1)); readErr <- err }()
	go func() {
		block := make([]byte, streamPayload)
		for {
			if _, err := out.Write(block); err != nil {
				writeErr <- err
				return
			}
		}
	}()
	_ = a.Close()
	waitDone(t, b, time.Second, "peer notices session close")
	for _, ch := range []chan error{readErr, writeErr} {
		select {
		case err := <-ch:
			if err == nil || err == io.EOF {
				t.Fatalf("close returned %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("stream I/O survived session close")
		}
	}
	if _, err := in.Write([]byte("late")); err == nil {
		t.Fatal("peer stream survived session close")
	}
	if _, err := a.OpenStream(context.Background(), 2); !errors.Is(err, ErrClosed) {
		t.Fatalf("open after session close: %v", err)
	}
	select {
	case _, ok := <-a.Streams():
		if !ok {
			t.Fatal("Streams channel closed")
		}
		t.Fatal("stream after close")
	default:
	}
}

func testStreamReconnect(t *testing.T, memory bool) {
	la, lb, a, b := streamLinks(t, memory)
	oldTag := a.transcriptHash
	out := openTestStream(t, a, 1)
	_ = nextStream(t, b, 1)
	_ = a.Close()
	waitDone(t, b, time.Second, "old session")
	a2 := nextSession(t, la, 3*time.Second).(*session)
	// Open before waiting for the accepting side's new Session notification.
	newOut := openTestStream(t, a2, 2)
	b2 := nextSession(t, lb, 3*time.Second).(*session)
	newIn := nextStream(t, b2, 2)
	if a2.transcriptHash == oldTag || newOut.owner != a2 || newIn.owner != b2 {
		t.Fatal("stream bound to old session")
	}
	if _, err := out.Write([]byte("old")); err == nil {
		t.Fatal("old stream survived reconnect")
	}
	done := make(chan error, 1)
	go func() { done <- newOut.CloseWrite() }()
	if _, err := io.ReadAll(newIn); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	exchange(t, a2, b2)
}

func testStreamHello(t *testing.T, s *session, id uint64) [streamHelloLen]byte {
	t.Helper()
	var h [streamHelloLen]byte
	copy(h[:4], streamMagic[:])
	h[4] = protoVersion
	binary.BigEndian.PutUint64(h[5:streamNonceOff], id)
	if _, err := rand.Read(h[streamNonceOff:streamTagOff]); err != nil {
		t.Fatal(err)
	}
	copy(h[streamTagOff:], s.transcriptHash[:])
	return h
}

func dialStreamTest(t *testing.T, l *Link) net.Conn {
	t.Helper()
	c, err := l.t.dial(context.Background(), l.peerAddr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err := c.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return c
}

func testStreamRejection(t *testing.T, memory bool) {
	la, _, a, b := streamLinks(t, memory)
	for _, kind := range []string{"old-session-tag", "wrong-secret", "changed-ID"} {
		t.Run(kind, func(t *testing.T) {
			c := dialStreamTest(t, la)
			h := testStreamHello(t, a, 10)
			keyOwner := a
			if kind == "wrong-secret" {
				keyOwner = &session{t: a.t, peerID: a.peerID, dialerID: a.dialerID, transcriptHash: a.transcriptHash, streamSecret: [32]byte{1}}
			}
			st, err := keyOwner.newStream(c, bufio.NewReader(c), h, true)
			if err != nil {
				t.Fatal(err)
			}
			wireHello := h
			if kind == "old-session-tag" {
				wireHello[streamTagOff] ^= 1
			}
			if kind == "changed-ID" {
				wireHello[5] ^= 1
			}
			if err := writeStreamHandshake(c, wireHello[:]); err != nil {
				t.Fatal(err)
			}
			if err := st.confirm(h[:], true); err == nil {
				t.Fatal("invalid stream authenticated")
			}
			select {
			case <-b.Streams():
				t.Fatal("invalid stream delivered")
			default:
			}
		})
	}
	exchange(t, a, b)
}

func testStreamReplay(t *testing.T, memory bool) {
	la, _, a, b := streamLinks(t, memory)
	c := &recordingConn{Conn: dialStreamTest(t, la)}
	h := testStreamHello(t, a, 19)
	st, err := a.newStream(c, bufio.NewReader(c), h, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeStreamHandshake(c, h[:]); err != nil {
		t.Fatal(err)
	}
	if err := st.confirm(h[:], true); err != nil {
		t.Fatal(err)
	}
	in := nextStream(t, b, 19)
	_ = c.Close()
	_ = in.Close()
	c.mu.Lock()
	wire := append([]byte(nil), c.out.Bytes()...)
	c.mu.Unlock()
	replay := dialStreamTest(t, la)
	// The listener may close before the replay's confirm is written.
	_ = writeStreamHandshake(replay, wire)
	var p [1]byte
	if n, err := replay.Read(p[:]); n != 0 || err == nil || isTimeout(err) {
		t.Fatalf("replay not rejected: %d %v", n, err)
	}
	select {
	case <-b.Streams():
		t.Fatal("replay delivered")
	default:
	}
	exchange(t, a, b)
}

func testStreamLimiter(t *testing.T, memory bool) {
	la, lb, a, b := streamLinks(t, memory)
	silent := make([]net.Conn, 2)
	for i := range silent {
		silent[i] = dialStreamTest(t, la)
		h := testStreamHello(t, a, uint64(i+1))
		if err := writeStreamHandshake(silent[i], h[:]); err != nil {
			t.Fatal(err)
		}
		want := i + 1
		waitFor(t, time.Second, "pending stream handshake", func() bool { return lb.hsLim.len() == want })
	}
	// No encrypted listener confirmation before the opener proves its key.
	_ = silent[0].SetReadDeadline(time.Now().Add(20 * time.Millisecond))
	var p [1]byte
	if n, err := silent[0].Read(p[:]); n != 0 || !isTimeout(err) {
		t.Fatalf("listener answered before confirmation: %d %v", n, err)
	}
	_ = silent[0].SetReadDeadline(time.Now().Add(time.Second))
	_ = openTestStream(t, a, 3)
	_ = nextStream(t, b, 3)
	if n, err := silent[0].Read(p[:]); n != 0 || err == nil || isTimeout(err) {
		t.Fatalf("oldest stream not evicted: %d %v", n, err)
	}
	_ = silent[1].Close()
	waitFor(t, time.Second, "handshake limiter released", func() bool { return lb.hsLim.len() == 0 })
	b.streamMu.Lock()
	nonces := len(b.streamNonces)
	b.streamMu.Unlock()
	if nonces != 1 {
		t.Fatalf("unauthenticated streams retained nonces: %d", nonces)
	}
	exchange(t, a, b)
}

func testStreamCancelOpen(t *testing.T, memory bool) {
	_, _, a, b := streamLinks(t, memory)
	// Stall the opener immediately after dialing a real transport connection.
	// Session ownership must cover the socket even before confirmation finishes.
	realDial := a.t.dialContext
	dialed := make(chan struct{})
	stalled, peer := net.Pipe()
	defer peer.Close()
	a.t.dialContext = func(ctx context.Context, _ string) (net.Conn, error) { close(dialed); return stalled, nil }
	// The input dial loop is waiting on the live session and will not read this hook.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := a.OpenStream(ctx, 9); done <- err }()
	<-dialed
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("context cancellation did not interrupt opening")
	}
	a.t.dialContext = realDial
	exchange(t, a, b)
}

func testStreamVersionMismatch(t *testing.T, memory bool) {
	la, lb, a, b := streamLinks(t, memory)
	for _, version := range []byte{1, 2} {
		c := dialStreamTest(t, la)
		h := append(append([]byte(nil), helloMagic[:]...), version)
		if err := writeStreamHandshake(c, h); err != nil {
			t.Fatal(err)
		}
		var prefix [5]byte
		if _, err := io.ReadFull(c, prefix[:]); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(prefix[:4], helloMagic[:]) || prefix[4] != protoVersion {
			t.Fatalf("hello prefix %x", prefix)
		}
		_, _ = io.Copy(io.Discard, c)
		_ = c.Close()
	}
	// The old session remains live; failed handshakes never replace it.
	waitFor(t, time.Second, "version mismatch release", func() bool { return lb.hsLim.len() == 0 })
	exchange(t, a, b)
}

// The memory network exposes TCP addresses but carries bytes through net.Pipe.
// Buffer the first write, like a TCP send buffer, so simultaneous session hellos
// do not deadlock. Subsequent writes retain net.Pipe's strict backpressure.
type streamTestConn struct {
	net.Conn
	local, remote net.Addr
	first         atomic.Bool
	firstDone     chan struct{}
	firstErr      error
}

func (c *streamTestConn) LocalAddr() net.Addr  { return c.local }
func (c *streamTestConn) RemoteAddr() net.Addr { return c.remote }
func (c *streamTestConn) Close() error {
	// TCP preserves already-buffered hello bytes across Close. Let the pipe
	// flush that first buffered write, but never let test cleanup hang.
	if c.first.Load() {
		timer := time.NewTimer(100 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-c.firstDone:
		case <-timer.C:
		}
	}
	return c.Conn.Close()
}
func (c *streamTestConn) Write(p []byte) (int, error) {
	if c.first.CompareAndSwap(false, true) {
		b := append([]byte(nil), p...)
		go func() { _, c.firstErr = c.Conn.Write(b); close(c.firstDone) }()
		return len(p), nil
	}
	<-c.firstDone
	if c.firstErr != nil {
		return 0, c.firstErr
	}
	return c.Conn.Write(p)
}

type streamTestListener struct {
	addr  *net.TCPAddr
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func (l *streamTestListener) Addr() net.Addr { return l.addr }
func (l *streamTestListener) Close() error   { l.once.Do(func() { close(l.done) }); return nil }
func (l *streamTestListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

type streamTestNetwork struct {
	mu        sync.Mutex
	listeners map[string]*streamTestListener
	seq       int
}

func (n *streamTestNetwork) listen() net.Listener {
	n.mu.Lock()
	defer n.mu.Unlock()
	l := &streamTestListener{addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 10000 + len(n.listeners)}, conns: make(chan net.Conn), done: make(chan struct{})}
	n.listeners[l.addr.String()] = l
	return l
}
func (n *streamTestNetwork) dial(ctx context.Context, addr string) (net.Conn, error) {
	n.mu.Lock()
	l := n.listeners[addr]
	n.seq++
	local := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 30000 + n.seq}
	n.mu.Unlock()
	if l == nil {
		return nil, errors.New("memory peer unavailable")
	}
	a, b := net.Pipe()
	d := &streamTestConn{Conn: a, local: local, remote: l.addr, firstDone: make(chan struct{})}
	s := &streamTestConn{Conn: b, local: l.addr, remote: local, firstDone: make(chan struct{})}
	select {
	case l.conns <- s:
		return d, nil
	case <-l.done:
		_ = a.Close()
		_ = b.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = a.Close()
		_ = b.Close()
		return nil, ctx.Err()
	}
}

// Short writes with timeout plus progress must refresh the stall window;
// zero progress, including a broken (0,nil) writer, must fail promptly.
type streamProgressConn struct {
	net.Conn
	deadlines   int
	write       func([]byte) (int, error)
	deadlineErr error
}

func (c *streamProgressConn) SetWriteDeadline(time.Time) error { c.deadlines++; return c.deadlineErr }
func (c *streamProgressConn) Write(p []byte) (int, error)      { return c.write(p) }

func TestStreamWriteProgress(t *testing.T) {
	if defaultTuning().streamWriteStall != 30*time.Second {
		t.Fatal("incorrect stream stall timeout")
	}
	for _, tc := range []struct {
		name  string
		n     int
		err   error
		want  error
		calls int
	}{
		{"short-progress", 1, nil, nil, 5},
		{"timeout-with-progress", 1, os.ErrDeadlineExceeded, nil, 5},
		{"no-progress", 0, nil, io.ErrNoProgress, 1},
		{"stalled", 0, os.ErrDeadlineExceeded, os.ErrDeadlineExceeded, 1},
		{"closed", 0, net.ErrClosed, net.ErrClosed, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &streamProgressConn{write: func([]byte) (int, error) { return tc.n, tc.err }}
			err := writeStreamProgress(c, []byte("hello"), time.Second)
			if !errors.Is(err, tc.want) || c.deadlines != tc.calls {
				t.Fatalf("write: %v, deadline refreshes %d", err, c.deadlines)
			}
		})
	}
	c := &streamProgressConn{deadlineErr: net.ErrClosed}
	if err := writeStreamProgress(c, []byte("x"), time.Second); !errors.Is(err, net.ErrClosed) {
		t.Fatal(err)
	}
}
