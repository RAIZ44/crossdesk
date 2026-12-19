package netlink

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// recordingConn keeps a copy of everything written and read, to play a
// passive eavesdropper.
type recordingConn struct {
	net.Conn
	mu      sync.Mutex
	out, in bytes.Buffer
}

func (c *recordingConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	c.out.Write(b)
	c.mu.Unlock()
	return c.Conn.Write(b)
}

func (c *recordingConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	c.mu.Lock()
	c.in.Write(b[:n])
	c.mu.Unlock()
	return n, err
}

func bufioReader(c net.Conn) *bufio.Reader { return bufio.NewReaderSize(c, readBufSize) }

// Two sessions with the same passphrase get unrelated keys, and an observer
// who knows the passphrase and recorded both clear-text hellos still cannot
// derive them (the ephemeral X25519 secret is required): forward secrecy.
func TestSessionKeysFreshAndForwardSecret(t *testing.T) {
	var rec *recordingConn
	_, _, _, _, d1, l1 := hsPair(t, func(c net.Conn) net.Conn { rec = &recordingConn{Conn: c}; return rec })
	_, _, _, _, d2, _ := hsPair(t, nil)

	// Both dialers have sealed exactly one frame (their confirm), so their
	// counters agree: equal keys would give equal ciphertexts.
	probe := []byte("same plaintext, same counter")
	f1, err := d1.send.appendFrame(nil, frameApp, probe)
	if err != nil {
		t.Fatal(err)
	}
	f2, _ := d2.send.appendFrame(nil, frameApp, probe)
	if bytes.Equal(f1, f2) {
		t.Fatal("two sessions with the same passphrase share keys")
	}
	// The real peer reads it.
	h, ct := splitFrame(t, f1)
	if _, p, err := l1.recv.open(h, ct); err != nil || !bytes.Equal(p, probe) {
		t.Fatalf("peer cannot open the frame: %v", err)
	}

	// Passive attacker who later learns the passphrase: master plus both
	// hellos, but no ephemeral private key.
	master, _ := deriveMaster(testPass, testTuning().kdfIter)
	rec.mu.Lock()
	dHello := append([]byte(nil), rec.out.Bytes()[:helloLen]...)
	lHello := append([]byte(nil), rec.in.Bytes()[:helloLen]...)
	rec.mu.Unlock()
	guesses := [][]byte{nil, make([]byte, 32), lHello[helloLen-ecdhPubLen:], dHello[helloLen-ecdhPubLen:]}
	for _, shared := range guesses {
		_, recv, err := sessionKeys(master, shared, dHello, lHello, false)
		if err != nil {
			t.Fatal(err)
		}
		recv.next() // skip the confirm's nonce, as the peer did
		h, ct := splitFrame(t, f1)
		if _, _, err := recv.open(h, ct); err == nil {
			t.Fatal("session decrypted without the ephemeral secret")
		}
	}
}

func TestPreparedSessionHello(t *testing.T) {
	id := randomID(t)
	local, err := newSessionHello(id, 12345)
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := newSessionHello(id, 12345)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(local.wire[helloNonceOff:helloPortOff], fresh.wire[helloNonceOff:helloPortOff]) ||
		bytes.Equal(local.wire[helloPubOff:], fresh.wire[helloPubOff:]) {
		t.Fatal("dial attempts reused a nonce or ephemeral key")
	}
	dc, lc := tcpPair(t)
	rec := &recordingConn{Conn: dc}
	master, err := deriveMaster(testPass, testTuning().kdfIter)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		hs  *hsResult
		err error
	}
	peerID := randomID(t)
	listener := make(chan result, 1)
	go func() {
		hs, err := handshake(lc, bufioReader(lc), false, hsConfig{master: master, id: peerID, port: 54321, timeout: time.Second})
		listener <- result{hs, err}
	}()
	dialer, err := handshake(rec, bufioReader(rec), true, hsConfig{master: master, id: id, local: local, timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	peer := <-listener
	if peer.err != nil {
		t.Fatal(peer.err)
	}
	rec.mu.Lock()
	wire := append([]byte(nil), rec.out.Bytes()...)
	rec.mu.Unlock()
	if len(wire) < helloLen || !bytes.Equal(wire[:helloLen], local.wire[:]) {
		t.Fatal("handshake replaced the prepared hello")
	}
	if dialer.peerPort != 54321 || peer.hs.peerPort != 12345 ||
		dialer.peerID != peerID || peer.hs.peerID != id ||
		dialer.transcriptHash != peer.hs.transcriptHash || dialer.streamSecret != peer.hs.streamSecret {
		t.Fatal("prepared hello did not authenticate the expected peer and stream material")
	}
}

func TestTruncatedSessionHelloDoesNotProtectSlot(t *testing.T) {
	hello, err := newSessionHello(randomID(t), DefaultPort)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	hc := hsConfig{id: randomID(t), onHello: func() { calls++ }}
	for n := 0; n < helloLen; n++ {
		_, _, err := readSessionHello(bytes.NewReader(hello.wire[:n]), hc, &hsResult{})
		if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("hello truncated at %d: %v", n, err)
		}
	}
	if calls != 0 {
		t.Fatal("truncated hello protected a limiter slot")
	}
}

// A connecting client that does not know the passphrase receives the
// listener's hello and nothing else: no confirm frame (an offline oracle)
// until it has proven the passphrase, and only a reject marker if it fails.
func TestListenerConfirmsOnlyAfterDialer(t *testing.T) {
	tu := testTuning()
	b, lb := startLink(t, "bee", Config{}, tu)
	c, err := net.Dial("tcp", addrOf(b))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	eph, _ := ecdh.X25519().GenerateKey(rand.Reader)
	hello := make([]byte, 0, helloLen)
	hello = append(hello, helloMagic[:]...)
	hello = append(hello, protoVersion)
	id := randomID(t)
	hello = append(hello, id[:]...)
	hello = append(hello, make([]byte, hsNonceLen)...)
	hello = binary.BigEndian.AppendUint16(hello, DefaultPort)
	hello = append(hello, eph.PublicKey().Bytes()...)
	if _, err := c.Write(hello); err != nil {
		t.Fatal(err)
	}
	theirs := make([]byte, helloLen)
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(c, theirs); err != nil {
		t.Fatalf("listener hello: %v", err)
	}
	if !bytes.Equal(theirs[:4], helloMagic[:]) || theirs[4] != protoVersion {
		t.Fatalf("hello header %x", theirs[:5])
	}
	_ = c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if n, err := c.Read(make([]byte, 64)); n != 0 || !isTimeout(err) {
		t.Fatalf("listener sent %d bytes (%v) before the dialer confirmed", n, err)
	}
	// A forged confirm frame.
	junk := make([]byte, 4+40)
	junk[3] = 40
	_, _ = rand.Read(junk[4:])
	if _, err := c.Write(junk); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	rest, _ := io.ReadAll(c)
	if !bytes.Equal(rest, rejectMarker[:]) {
		t.Fatalf("after a bad confirm got %x, want only the reject marker", rest)
	}
	waitFor(t, time.Second, "mismatch logged", func() bool { return lb.contains("passphrase mismatch") })
}

// A v1 peer (old build) is reported as a version mismatch, not as garbage
// or a bare EOF; and our hello starts with the same magic followed by v3 so
// the old build reports the same.
func TestOldVersionRejectedCleanly(t *testing.T) {
	tu := testTuning()
	b, lb := startLink(t, "bee", Config{}, tu)
	c, err := net.Dial("tcp", addrOf(b))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	v1 := append(append([]byte{}, helloMagic[:]...), 1)
	v1 = append(v1, make([]byte, 16+32)...) // v1 hello: 53 bytes
	if _, err := c.Write(v1); err != nil {
		t.Fatal(err)
	}
	hdr := make([]byte, 5)
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(c, hdr); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(hdr[:4], helloMagic[:]) || hdr[4] != protoVersion {
		t.Fatalf("our hello header %x", hdr)
	}
	waitFor(t, 2*time.Second, "version mismatch logged", func() bool {
		return lb.contains("peer speaks v1, we speak v3")
	})
}

func TestSilentConnectionHelloDeadline(t *testing.T) {
	tu := testTuning()
	tu.handshakeTimeout = 10 * time.Second
	tu.helloTimeout = 300 * time.Millisecond
	b, _ := startLink(t, "bee", Config{}, tu)
	c, err := net.Dial("tcp", addrOf(b))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	t0 := time.Now()
	_, _ = io.Copy(io.Discard, c) // returns when the node hangs up
	if el := time.Since(t0); el > 2*time.Second {
		t.Fatalf("silent connection held for %v despite a %v hello deadline", el, tu.helloTimeout)
	}
}

func TestHSLimiter(t *testing.T) {
	conn := func() net.Conn {
		a, b := net.Pipe()
		t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
		return a
	}
	h := newHSLimiter(4, 2)
	a1, v := h.admit(conn(), "A")
	a2, v2 := h.admit(conn(), "A")
	if len(v)+len(v2) != 0 {
		t.Fatal("evicted below the limits")
	}
	// Third from the same source evicts that source's oldest.
	a3, v := h.admit(conn(), "A")
	if len(v) != 1 || v[0] != a1 || !h.wasEvicted(a1) {
		t.Fatalf("per-IP cap: victims %v", v)
	}
	if h.release(a1) {
		t.Fatal("release of an evicted entry must report false")
	}
	// Connections that already sent their hello are evicted last.
	h.helloDone(a2)
	a4, v := h.admit(conn(), "A")
	if len(v) != 1 || v[0] != a3 {
		t.Fatal("silent connection should be evicted before one that sent its hello")
	}
	// Global cap: other sources cannot be refused; the oldest silent goes.
	b1, _ := h.admit(conn(), "B")
	b2, _ := h.admit(conn(), "B")
	c1, v := h.admit(conn(), "C")
	if len(v) != 1 || v[0] != a4 {
		t.Fatalf("global cap: wrong victim")
	}
	if h.len() != 4 {
		t.Fatalf("pending %d, want 4", h.len())
	}
	// A finished handshake can no longer be evicted.
	if !h.release(b1) || !h.release(b1) {
		t.Fatal("release")
	}
	for i := 0; i < 10; i++ {
		e, _ := h.admit(conn(), "D")
		h.release(e)
	}
	if h.wasEvicted(b1) {
		t.Fatal("released entry evicted")
	}
	_ = b2
	_ = c1
}

// A received session hello must protect its limiter slot before the listener
// builds or writes its reply. Stream dispatch already read from the socket;
// doing the session's write first leaves an active peer classified as silent.
func TestSessionHelloProtectsSlotBeforeReply(t *testing.T) {
	l, _ := startLink(t, "listener", Config{}, testTuning())
	peer, accepted := net.Pipe()
	c := &helloReplyConn{Conn: accepted, writing: make(chan struct{})}
	lim := newHSLimiter(2, 2)
	e, _ := lim.admit(c, "peer")
	silent, silentPeer := net.Pipe()
	t.Cleanup(func() { _ = silent.Close(); _ = silentPeer.Close() })
	silentEntry, _ := lim.admit(silent, "silent")
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, _ = l.acceptHandshake(c, func() { lim.helloDone(e) })
	}()
	t.Cleanup(func() { _ = peer.Close(); _ = c.Close(); <-done })
	if err := peer.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	eph, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := randomID(t)
	hello := append([]byte(nil), helloMagic[:]...)
	hello = append(hello, protoVersion)
	hello = append(hello, id[:]...)
	hello = append(hello, make([]byte, hsNonceLen)...)
	hello = binary.BigEndian.AppendUint16(hello, DefaultPort)
	hello = append(hello, eph.PublicKey().Bytes()...)
	if _, err := peer.Write(hello); err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.writing:
	case <-time.After(2 * time.Second):
		t.Fatal("listener did not start its hello reply")
	}
	// The reply is blocked on net.Pipe: the peer has sent its entire hello,
	// but deliberately is not reading the listener's hello yet.
	_, victims := lim.admit(silentPeer, "newcomer")
	if len(victims) != 1 || victims[0] != silentEntry {
		t.Fatal("received hello was still classified as silent during the reply")
	}
}

type helloReplyConn struct {
	net.Conn
	writing chan struct{}
	once    sync.Once
}

func (c *helloReplyConn) Write(b []byte) (int, error) {
	c.once.Do(func() { close(c.writing) })
	return c.Conn.Write(b)
}

func TestEvictedHandshakeResetsTCP(t *testing.T) {
	peer, accepted := tcpPair(t)
	if err := closeEvictedHandshake(accepted); err != nil {
		t.Fatal(err)
	}
	if err := peer.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var b [1]byte
	if n, err := peer.Read(b[:]); n != 0 || !isConnReset(err) {
		t.Fatalf("evicted connection did not reset: %d %v", n, err)
	}
}

// mergedListener accepts on several listeners (here 127.0.0.1 and ::1), so
// a test can connect to one node from two distinct source addresses.
type mergedListener struct {
	ls   []net.Listener
	ch   chan net.Conn
	done chan struct{}
	once sync.Once
}

func newMergedListener(ls ...net.Listener) *mergedListener {
	m := &mergedListener{ls: ls, ch: make(chan net.Conn), done: make(chan struct{})}
	for _, l := range ls {
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				select {
				case m.ch <- c:
				case <-m.done:
					_ = c.Close()
					return
				}
			}
		}()
	}
	return m
}

func (m *mergedListener) Accept() (net.Conn, error) {
	select {
	case c := <-m.ch:
		return c, nil
	case <-m.done:
		return nil, net.ErrClosed
	}
}

func (m *mergedListener) Close() error {
	m.once.Do(func() {
		close(m.done)
		for _, l := range m.ls {
			_ = l.Close()
		}
	})
	return nil
}

func (m *mergedListener) Addr() net.Addr { return m.ls[0].Addr() }

// The finding's attack: a LAN host without the passphrase keeps every
// handshake slot busy with silent connections and reconnects as soon as one
// is dropped. The real peer must still get in, and once connected its
// session must survive the flood.
func TestHandshakeFloodCannotLockOutPeer(t *testing.T) {
	for _, tc := range []struct {
		name  string
		perIP int
	}{
		{"per-IP cap", 2},
		{"global cap eviction", 1000}, // one source can fill every slot
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln4, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			ln6, err := net.Listen("tcp", "[::1]:0")
			if err != nil {
				_ = ln4.Close()
				t.Skipf("no IPv6 loopback: %v", err)
			}
			tu := testTuning()
			tu.listener = newMergedListener(ln4, ln6)
			tu.handshakeTimeout = 5 * time.Second // production values
			tu.helloTimeout = time.Second
			tu.maxHandshakesPerIP = tc.perIP
			b, lb := startLink(t, "bee", Config{}, tu)
			attackAddr := ln6.Addr().String()

			ctx, stop := context.WithCancel(context.Background())
			var wg sync.WaitGroup
			var conns atomic.Int64
			for i := 0; i < 2*tu.maxHandshakes; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for {
						select {
						case <-ctx.Done():
							return
						default:
						}
						c, err := net.DialTimeout("tcp", attackAddr, time.Second)
						if err != nil {
							time.Sleep(time.Millisecond)
							continue
						}
						conns.Add(1)
						// Keep cancellation state only for this live connection.
						// A goroutine waiting on stop for every past connection
						// grows without bound during fast limiter eviction.
						closeOnStop := context.AfterFunc(ctx, func() { _ = c.Close() })
						_, _ = io.Copy(io.Discard, c) // sit silent until dropped
						closeOnStop()
						_ = c.Close()
					}
				}()
			}
			defer func() { stop(); wg.Wait() }()
			waitFor(t, 3*time.Second, "flood saturating the limiter", func() bool {
				return b.hsLim.len() >= min(tc.perIP, tu.maxHandshakes)
			})

			ta := testTuning()
			a, _ := startLink(t, "ay", Config{Peer: ln4.Addr().String()}, ta)
			sa := nextSession(t, a, 4*time.Second)
			sb := nextSession(t, b, 4*time.Second)
			time.Sleep(500 * time.Millisecond) // flood continues
			select {
			case <-sa.Done():
				t.Fatal("live session torn down by the flood")
			case <-sb.Done():
				t.Fatal("live session torn down by the flood")
			default:
			}
			exchange(t, sa, sb)
			t.Logf("attacker opened %d connections; pending %d", conns.Load(), b.hsLim.len())
			if n := b.hsLim.len(); n > tu.maxHandshakes {
				t.Fatalf("%d pending handshakes exceed the cap %d", n, tu.maxHandshakes)
			}
			if !lb.contains("dropped the oldest") {
				t.Fatal("eviction never happened; the test did not exercise the limit")
			}
		})
	}
}

func TestGenerateKeyAndStrengthWarning(t *testing.T) {
	re := regexp.MustCompile(`^([A-Z2-7]{4}-){6}[A-Z2-7]{4}$`)
	k1, k2 := GenerateKey(), GenerateKey()
	if !re.MatchString(k1) || k1 == k2 {
		t.Fatalf("keys %q %q", k1, k2)
	}
	if w := PassphraseStrengthWarning(k1); w != "" {
		t.Fatalf("generated key warned: %s", w)
	}
	// Sloppy typing of a generated key still matches the canonical form.
	sloppy := strings.ToLower(strings.ReplaceAll(k1, "-", " "))
	sloppy = strings.NewReplacer("o", "0", "i", "1", "b", "8").Replace(sloppy)
	if got, ok := canonicalKey(sloppy); !ok || got != k1 {
		t.Fatalf("canonicalKey(%q) = %q, %v", sloppy, got, ok)
	}
	cfg, _, err := normalizeConfig(Config{Passphrase: sloppy})
	if err != nil || cfg.Passphrase != k1 {
		t.Fatalf("normalizeConfig kept %q (%v)", cfg.Passphrase, err)
	}
	if _, ok := canonicalKey(k1 + "A"); ok {
		t.Fatal("over-long key accepted as generated")
	}
	if _, ok := canonicalKey(testPass); ok {
		t.Fatal("ordinary passphrase treated as a generated key")
	}

	for _, weak := range []string{"hunter22", "password123", "Summer2026!", "aaaaaaaaaaaaaaaaaaaaaa", "abababababababababab"} {
		w := PassphraseStrengthWarning(weak)
		if w == "" {
			t.Errorf("no warning for %q", weak)
		}
		if !strings.Contains(w, "offline") {
			t.Errorf("warning does not explain the offline risk: %s", w)
		}
		if strings.Contains(w, weak) {
			t.Errorf("warning echoes the passphrase")
		}
	}
	for _, ok := range []string{testPass, "correct horse battery staple", "Tr0ub4dor&3-xkcd-936!"} {
		if w := PassphraseStrengthWarning(ok); w != "" {
			t.Errorf("warning for %q: %s", ok, w)
		}
	}
}

func TestWrongPassphraseRejectedByListenerFirst(t *testing.T) {
	// The dialer learns about the mismatch from the reject marker, not EOF.
	dc, lc := tcpPair(t)
	m1, _ := deriveMaster("first passphrase", 1000)
	m2, _ := deriveMaster("second passphrase", 1000)
	errc := make(chan error, 1)
	go func() {
		_, err := handshake(lc, bufioReader(lc), false, hsConfig{master: m2, id: randomID(t), timeout: 2 * time.Second})
		errc <- err
	}()
	_, err := handshake(dc, bufioReader(dc), true, hsConfig{master: m1, id: randomID(t), timeout: 2 * time.Second})
	if !errors.Is(err, errPassphrase) {
		t.Fatalf("dialer: %v", err)
	}
	if err := <-errc; !errors.Is(err, errPassphrase) {
		t.Fatalf("listener: %v", err)
	}
}

// isConnReset reports a TCP reset. Windows reports it as WSAECONNRESET
// (10054), which syscall.ECONNRESET does not match there.
func isConnReset(err error) bool {
	if errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	var errno syscall.Errno
	return runtime.GOOS == "windows" && errors.As(err, &errno) && errno == 10054
}
