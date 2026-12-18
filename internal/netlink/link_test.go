package netlink

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RAIZ44/crossdesk/internal/proto"
)

func sampleMessages() []proto.Message {
	return []proto.Message{
		{Type: proto.THello, Version: proto.Version, Name: "node", OS: "darwin", PeerSide: proto.SideRight, ScreenH: 1117},
		{Type: proto.TEnter, Frac: 0.25},
		{Type: proto.TMouseMove, DX: 1.5, DY: -3},
		{Type: proto.TButton, Button: 1, Down: true},
		{Type: proto.TScroll, DY: 120},
		{Type: proto.TKey, HID: 0x04, Down: true},
		{Type: proto.TClipboard, Text: strings.Repeat("clip\n", 20000)},
		{Type: proto.TReleaseAll},
		{Type: proto.TLeave, Frac: -1},
	}
}

func exchange(t *testing.T, from, to Session) {
	t.Helper()
	exchangeMsgs(t, from, to, sampleMessages())
}

// exchangeNoClip is exchange without the clipboard: used for the reverse
// direction of a simultaneous exchange, because a clipboard queued while
// the peer's is still arriving supersedes it (see conn.go).
func exchangeNoClip(t *testing.T, from, to Session) {
	t.Helper()
	var msgs []proto.Message
	for _, m := range sampleMessages() {
		if m.Type != proto.TClipboard {
			msgs = append(msgs, m)
		}
	}
	exchangeMsgs(t, from, to, msgs)
}

func exchangeMsgs(t *testing.T, from, to Session, msgs []proto.Message) {
	t.Helper()
	errc := make(chan error, 1)
	go func() {
		for _, m := range msgs {
			if err := from.Send(m); err != nil {
				errc <- err
				return
			}
		}
		errc <- nil
	}()
	// High-priority messages keep their order. The clipboard travels on the
	// low-priority bulk path, so later input may overtake it.
	var hi, bulk []proto.Message
	for _, m := range msgs {
		if m.Type == proto.TClipboard {
			bulk = append(bulk, m)
		} else {
			hi = append(hi, m)
		}
	}
	for range msgs {
		got := recvTimeout(t, to, 3*time.Second)
		want := &hi
		if got.Type == proto.TClipboard {
			want = &bulk
		}
		if len(*want) == 0 || !reflect.DeepEqual(got, (*want)[0]) {
			t.Fatalf("unexpected or out-of-order %v message", got.Type)
		}
		*want = (*want)[1:]
	}
	if err := <-errc; err != nil {
		t.Fatalf("Send: %v", err)
	}
}

func TestHandshakeAndMessages(t *testing.T) {
	tu := testTuning()
	b, _ := startLink(t, "bee", Config{}, tu)
	a, _ := startLink(t, "ay", Config{Peer: addrOf(b)}, tu)
	sa := nextSession(t, a, 3*time.Second)
	sb := nextSession(t, b, 3*time.Second)
	if sa.PeerName() != "bee" || sb.PeerName() != "ay" {
		t.Fatalf("peer names: %q %q", sa.PeerName(), sb.PeerName())
	}
	if sa.RemoteAddr() != addrOf(b) {
		t.Errorf("RemoteAddr = %q, want %q", sa.RemoteAddr(), addrOf(b))
	}

	// Both directions at once.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); exchangeNoClip(t, sb, sa) }()
	exchange(t, sa, sb)
	wg.Wait()

	// A maximum-size clipboard crosses in one frame.
	big := proto.Message{Type: proto.TClipboard, Text: strings.Repeat("x", proto.MaxText)}
	if err := sa.Send(big); err != nil {
		t.Fatal(err)
	}
	if got := recvTimeout(t, sb, 5*time.Second); got.Text != big.Text {
		t.Fatalf("big clipboard corrupted (len %d)", len(got.Text))
	}

	// Idle for several dead-timeouts: heartbeats keep it alive and never
	// surface from Recv.
	time.Sleep(4 * tu.deadTimeout)
	select {
	case <-sa.Done():
		t.Fatal("idle session died despite heartbeats")
	default:
	}
	want := proto.Message{Type: proto.TKey, HID: 0xE0, Down: false}
	if err := sb.Send(want); err != nil {
		t.Fatal(err)
	}
	if got := recvTimeout(t, sa, time.Second); !reflect.DeepEqual(got, want) {
		t.Fatalf("after idle got %+v", got)
	}

	// Oversized messages are rejected synchronously without killing the session.
	huge := proto.Message{Type: proto.THello, Name: strings.Repeat("n", proto.MaxText), OS: strings.Repeat("o", proto.MaxText)}
	if err := sa.Send(huge); !errors.Is(err, errTooLarge) {
		t.Fatalf("oversized Send: %v", err)
	}

	// Local close: Recv fails at once, the peer notices.
	_ = sa.Close()
	if _, err := sa.Recv(); !errors.Is(err, ErrClosed) {
		t.Fatalf("Recv after Close: %v", err)
	}
	if err := sa.Send(want); !errors.Is(err, ErrClosed) {
		t.Fatalf("Send after Close: %v", err)
	}
	waitDone(t, sb, 2*time.Second, "peer of closed session")
}

func TestWrongPassphrase(t *testing.T) {
	tu := testTuning()
	b, lb := startLink(t, "bee", Config{Passphrase: "correct horse battery"}, tu)
	a, la := startLink(t, "ay", Config{Passphrase: "wrong horse battery", Peer: addrOf(b)}, tu)
	waitFor(t, 3*time.Second, "passphrase mismatch logged on both ends", func() bool {
		return la.contains("passphrase mismatch") && lb.contains("passphrase mismatch")
	})
	for _, l := range []*Link{a, b} {
		select {
		case s := <-l.Sessions():
			t.Fatalf("session surfaced despite wrong passphrase: %v", s.RemoteAddr())
		case <-time.After(300 * time.Millisecond):
		}
	}
	if la.contains("wrong horse") || lb.contains("correct horse") {
		t.Fatal("passphrase leaked into the log")
	}
}

func TestTamperedFrames(t *testing.T) {
	good := proto.Message{Type: proto.TKey, HID: 0x2C, Down: true}
	cases := []struct {
		name   string
		mangle func(f []byte) []byte
		logged string
	}{
		{"ciphertext bit flip", func(f []byte) []byte { f[6] ^= 0x01; return f }, "authentication failed"},
		{"tag bit flip", func(f []byte) []byte { f[len(f)-1] ^= 0x80; return f }, "authentication failed"},
		{"length changed (authenticated as AAD)", func(f []byte) []byte {
			binary.BigEndian.PutUint32(f[:4], binary.BigEndian.Uint32(f[:4])+1)
			return append(f, 0)
		}, "authentication failed"},
		{"huge length", func(f []byte) []byte { binary.BigEndian.PutUint32(f[:4], 0xFFFFFFF0); return f }, "invalid frame length"},
		{"tiny length", func(f []byte) []byte { binary.BigEndian.PutUint32(f[:4], 3); return f }, "invalid frame length"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tu := testTuning()
			tu.deadTimeout = 3 * time.Second
			b, lb := startLink(t, "bee", Config{}, tu)
			f := dialFake(t, addrOf(b), testPass)
			sb := nextSession(t, b, 3*time.Second)
			if sb.PeerName() != "fake" {
				t.Fatalf("peer name %q", sb.PeerName())
			}
			f.write(t, f.frame(t, frameApp, &good))
			if got := recvTimeout(t, sb, time.Second); !reflect.DeepEqual(got, good) {
				t.Fatalf("got %+v", got)
			}
			f.write(t, tc.mangle(f.frame(t, frameApp, &good)))
			waitDone(t, sb, time.Second, "tampered stream")
			if _, err := sb.Recv(); !errors.Is(err, ErrClosed) {
				t.Fatalf("Recv after tamper: %v", err)
			}
			waitFor(t, time.Second, "reason logged", func() bool { return lb.contains(tc.logged) })
		})
	}
}

func TestReplayedFrameRejected(t *testing.T) {
	tu := testTuning()
	tu.deadTimeout = 3 * time.Second
	b, lb := startLink(t, "bee", Config{}, tu)
	f := dialFake(t, addrOf(b), testPass)
	sb := nextSession(t, b, 3*time.Second)
	m := proto.Message{Type: proto.TButton, Button: 1, Down: true}
	fr := f.frame(t, frameApp, &m)
	f.write(t, fr)
	recvTimeout(t, sb, time.Second)
	f.write(t, fr) // same frame again: the receive counter has moved on
	waitDone(t, sb, time.Second, "replayed frame")
	waitFor(t, time.Second, "reason logged", func() bool { return lb.contains("authentication failed") })
}

func TestHeartbeatTimeout(t *testing.T) {
	tu := testTuning() // ping 50ms, dead 400ms
	b, lb := startLink(t, "bee", Config{}, tu)
	f := dialFake(t, addrOf(b), testPass) // completes the handshake, then goes silent
	sb := nextSession(t, b, 3*time.Second)
	t0 := time.Now()
	waitDone(t, sb, 2*time.Second, "silent peer")
	el := time.Since(t0)
	if el < tu.deadTimeout*6/8 {
		t.Fatalf("declared dead too early: %v", el)
	}
	waitFor(t, time.Second, "timeout logged", func() bool { return lb.contains("timed out") })
	if _, err := sb.Recv(); !errors.Is(err, ErrClosed) {
		t.Fatalf("Recv: %v", err)
	}

	// The real node pinged us meanwhile, and pings are authenticated frames.
	pings := 0
	for {
		kind, _, err := readFrame(f.br, f.hs.recv, maxFrameLen)
		if err != nil {
			break
		}
		if kind == framePing {
			pings++
		}
	}
	if pings < 3 {
		t.Fatalf("only %d pings received from the real node", pings)
	}
}

func TestPeerResponsiveToPings(t *testing.T) {
	// A fake peer that only answers with pings (never app data) stays alive.
	tu := testTuning()
	b, _ := startLink(t, "bee", Config{}, tu)
	f := dialFake(t, addrOf(b), testPass)
	sb := nextSession(t, b, 3*time.Second)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
			}
			fr, err := f.hs.send.appendFrame(nil, framePing, nil)
			if err != nil {
				return
			}
			if _, err := f.conn.Write(fr); err != nil {
				return
			}
		}
	}()
	go func() { _, _ = io.Copy(io.Discard, f.br) }()
	select {
	case <-sb.Done():
		t.Fatal("session died although the peer pings")
	case <-time.After(3 * tu.deadTimeout):
	}
}

func TestSendNeverBlocksOnStalledPeer(t *testing.T) {
	tu := testTuning()
	tu.deadTimeout = 5 * time.Second // keep the heartbeat out of it
	b, lb := startLink(t, "bee", Config{}, tu)
	f := dialFake(t, addrOf(b), testPass)
	sb := nextSession(t, b, 3*time.Second)
	// The fake keeps pinging (so it looks alive) but never reads.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
			}
			fr, err := f.hs.send.appendFrame(nil, framePing, nil)
			if err != nil {
				return
			}
			if _, err := f.conn.Write(fr); err != nil {
				return
			}
		}
	}()
	clip := proto.Message{Type: proto.TClipboard, Text: strings.Repeat("z", 1<<20)}
	deadline := time.Now().Add(15 * time.Second)
	for i := 0; ; i++ {
		m := proto.Message{Type: proto.TKey, HID: 0x04, Down: i%2 == 0}
		if i%1000 == 0 {
			m = clip
		}
		t0 := time.Now()
		err := sb.Send(m)
		if d := time.Since(t0); d > 50*time.Millisecond {
			t.Fatalf("Send blocked for %v", d)
		}
		if err != nil {
			if !errors.Is(err, ErrClosed) {
				t.Fatalf("Send error %v does not wrap ErrClosed", err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("stalled peer never detected")
		}
	}
	waitDone(t, sb, time.Second, "stalled session")
	if !lb.contains("stalled") {
		t.Fatalf("stall reason not logged:\n%s", lb)
	}
}

func TestSilentConnectionTimesOut(t *testing.T) {
	tu := testTuning()
	tu.handshakeTimeout = 300 * time.Millisecond
	b, lb := startLink(t, "bee", Config{}, tu)
	c, err := net.Dial("tcp", addrOf(b))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	t0 := time.Now()
	_, _ = io.Copy(io.Discard, c) // returns when the node hangs up
	if el := time.Since(t0); el > 2*time.Second {
		t.Fatalf("silent connection held for %v", el)
	}

	// Garbage is rejected as a non-peer.
	c2, err := net.Dial("tcp", addrOf(b))
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	_, _ = io.WriteString(c2, "GET / HTTP/1.1\r\nHost: x\r\n\r\n"+strings.Repeat(".", 64))
	waitFor(t, 2*time.Second, "non-peer logged", func() bool { return lb.contains("not a Crossdesk peer") })
}

func TestCloseWithPendingHandshake(t *testing.T) {
	tu := testTuning()
	tu.handshakeTimeout = 30 * time.Second
	lb := &logBuf{}
	b, err := start(context.Background(), Config{Passphrase: testPass, Logf: lb.logf}, tu)
	if err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("tcp", addrOf(b))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	waitFor(t, 2*time.Second, "handshake in flight", func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return len(b.conns) == 1
	})
	t0 := time.Now()
	_ = b.Close()
	if el := time.Since(t0); el > time.Second {
		t.Fatalf("Close took %v", el)
	}
	_ = b.Close() // idempotent
}

func TestContextCancelClosesLink(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	l, err := start(ctx, Config{Passphrase: testPass}, testTuning())
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-l.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("link not closed after context cancel")
	}
}

// --- duplicate-connection resolution ---

func pipeSession(t *testing.T, l *Link, peer, dialer nodeID) *session {
	t.Helper()
	c1, c2 := net.Pipe()
	t.Cleanup(func() { _ = c2.Close() })
	go func() { _, _ = io.Copy(io.Discard, c2) }()
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	send, _ := newCipherState(key)
	recv, _ := newCipherState(key)
	return newSession(c1, bufio.NewReader(c1), &hsResult{peerID: peer, dialerID: dialer, send: send, recv: recv}, &l.t, l.logf)
}

func TestRegisterDuplicateRule(t *testing.T) {
	tu := testTuning()
	tu.pingInterval = 0
	tu.deadTimeout = time.Minute
	newLink := func() *Link {
		return &Link{t: tu, logf: func(string, ...any) {}, notify: make(chan struct{}, 1)}
	}
	ids := []nodeID{randomID(t), randomID(t), randomID(t)}
	for i := range ids {
		for j := i + 1; j < len(ids); j++ {
			if bytes.Compare(ids[i][:], ids[j][:]) > 0 {
				ids[i], ids[j] = ids[j], ids[i]
			}
		}
	}
	small, large, other := ids[0], ids[1], ids[2]
	me := small // this node; peer is "large"

	check := func(name string, l *Link, want *session, dead ...*session) {
		t.Helper()
		if l.current() != want {
			t.Fatalf("%s: wrong session kept", name)
		}
		if want.isDone() {
			t.Fatalf("%s: kept session is closed", name)
		}
		for _, d := range dead {
			if !d.isDone() {
				t.Fatalf("%s: losing session still open", name)
			}
		}
	}
	finish := func(l *Link) {
		l.mu.Lock()
		if l.cur != nil {
			l.cur.closeWith(nil, true)
		}
		l.mu.Unlock()
		l.wg.Wait()
	}

	t.Run("smaller dialer first stays", func(t *testing.T) {
		l := newLink()
		mine := pipeSession(t, l, large, me)
		theirs := pipeSession(t, l, large, large)
		if !l.register(mine) || l.register(theirs) {
			t.Fatal("register results")
		}
		check("", l, mine, theirs)
		finish(l)
	})
	t.Run("smaller dialer second replaces", func(t *testing.T) {
		l := newLink()
		theirs := pipeSession(t, l, large, large)
		mine := pipeSession(t, l, large, me)
		if !l.register(theirs) || !l.register(mine) {
			t.Fatal("register results")
		}
		check("", l, mine, theirs)
		finish(l)
	})
	t.Run("same dialer newer wins", func(t *testing.T) {
		l := newLink()
		oldS := pipeSession(t, l, large, large)
		newS := pipeSession(t, l, large, large)
		l.register(oldS)
		l.register(newS)
		check("", l, newS, oldS)
		finish(l)
	})
	t.Run("different peer never displaces", func(t *testing.T) {
		l := newLink()
		s1 := pipeSession(t, l, large, me)
		s2 := pipeSession(t, l, other, small)
		l.register(s1)
		if l.register(s2) {
			t.Fatal("stranger displaced live session")
		}
		check("", l, s1, s2)
		finish(l)
	})
	t.Run("after death anything goes", func(t *testing.T) {
		l := newLink()
		s1 := pipeSession(t, l, large, me)
		l.register(s1)
		_ = s1.Close()
		s2 := pipeSession(t, l, large, large)
		if !l.register(s2) {
			t.Fatal("replacement rejected after old session died")
		}
		check("", l, s2, s1)
		finish(l)
	})
}

// drainSessions counts every session a link surfaces.
func drainSessions(l *Link, n *atomic.Int32) {
	go func() {
		for {
			select {
			case <-l.Sessions():
				n.Add(1)
			case <-l.Done():
				return
			}
		}
	}()
}

func TestDuplicateConnectionsBothDial(t *testing.T) {
	for iter := 0; iter < 3; iter++ {
		lnA, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		lnB, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		ta, tb := testTuning(), testTuning()
		ta.listener, tb.listener = lnA, lnB
		// Both have Peer set, so both dial at once and two connections race.
		a, la := startLink(t, "ay", Config{Peer: lnB.Addr().String()}, ta)
		b, lb := startLink(t, "bee", Config{Peer: lnA.Addr().String()}, tb)
		var na, nb atomic.Int32
		drainSessions(a, &na)
		drainSessions(b, &nb)

		paired := func() bool {
			sa, sb := a.current(), b.current()
			return sa != nil && sb != nil &&
				sa.conn.LocalAddr().String() == sb.conn.RemoteAddr().String() &&
				sa.conn.RemoteAddr().String() == sb.conn.LocalAddr().String()
		}
		waitFor(t, 5*time.Second, "one shared session", paired)
		time.Sleep(200 * time.Millisecond) // let any losing duplicate finish dying
		waitFor(t, 2*time.Second, "one shared session", paired)
		sa, sb := a.current(), b.current()
		ca, cb := na.Load(), nb.Load()

		wantDialer := a.id
		if bytes.Compare(b.id[:], a.id[:]) < 0 {
			wantDialer = b.id
		}
		if sa.dialerID != wantDialer || sb.dialerID != wantDialer {
			t.Fatalf("kept session was not dialed by the smaller NodeID")
		}
		// Stable: no churn, no further sessions.
		time.Sleep(4 * ta.deadTimeout)
		if a.current() != sa || b.current() != sb || na.Load() != ca || nb.Load() != cb {
			t.Fatalf("iteration %d: sessions churned (a %d->%d, b %d->%d)\n%s", iter, ca, na.Load(), cb, nb.Load(), la)
		}
		exchange(t, sa, sb)
		t.Logf("iteration %d: duplicate resolved during startup: %v", iter, la.contains("duplicate") || lb.contains("duplicate"))
		_ = a.Close()
		_ = b.Close()
	}
}

func TestReconnect(t *testing.T) {
	tu := testTuning()
	b, _ := startLink(t, "bee", Config{}, tu)
	bAddr := addrOf(b)
	a, _ := startLink(t, "ay", Config{Peer: bAddr}, tu)
	sa1 := nextSession(t, a, 3*time.Second)
	sb1 := nextSession(t, b, 3*time.Second)

	// Session dropped by the listener: the dialer notices and redials.
	_ = sb1.Close()
	waitDone(t, sa1, 2*time.Second, "dialer side after peer close")
	sa2 := nextSession(t, a, 3*time.Second)
	sb2 := nextSession(t, b, 3*time.Second)
	exchange(t, sa2, sb2)

	// Whole peer process restarts on the same port.
	_ = b.Close()
	waitDone(t, sa2, 2*time.Second, "dialer side after peer shutdown")
	tu2 := tu
	tu2.listenAddr = bAddr
	b2, _ := startLink(t, "bee2", Config{}, tu2)
	sa3 := nextSession(t, a, 5*time.Second)
	sb3 := nextSession(t, b2, 5*time.Second)
	if sa3.PeerName() != "bee2" {
		t.Fatalf("reconnected to %q", sa3.PeerName())
	}
	exchange(t, sb3, sa3)
}

func TestConfigValidation(t *testing.T) {
	bad := []Config{
		{Passphrase: "short"},
		{Passphrase: "1234567"},
		{Passphrase: testPass, Port: -1},
		{Passphrase: testPass, Port: 65535},
		{Passphrase: testPass, Peer: "host:notaport"},
		{Passphrase: testPass, Peer: ":24800"},
		{Passphrase: testPass, Peer: "host:0"},
	}
	for _, c := range bad {
		if _, _, err := normalizeConfig(c); err == nil {
			t.Errorf("config %+v accepted", c)
		}
	}
	if _, err := Start(context.Background(), Config{Passphrase: "short"}); err == nil {
		t.Error("Start accepted a short passphrase")
	}
	c, peer, err := normalizeConfig(Config{Passphrase: "ünïcødé!", Name: "bad\x1b[31mname"})
	if err != nil {
		t.Fatalf("8-rune passphrase rejected: %v", err)
	}
	if c.Port != DefaultPort || peer != "" || c.Name != "bad[31mname" {
		t.Errorf("defaults: port %d peer %q name %q", c.Port, peer, c.Name)
	}
	peers := map[string]string{
		"mac.local":        "mac.local:24800",
		"10.0.0.2:4000":    "10.0.0.2:4000",
		"fe80::1":          "[fe80::1]:24800",
		"[fe80::1]":        "[fe80::1]:24800",
		"[fe80::1]:9":      "[fe80::1]:9",
		" 192.168.1.5 ":    "192.168.1.5:24800",
		"winbox.lan:24800": "winbox.lan:24800",
	}
	for in, want := range peers {
		_, got, err := normalizeConfig(Config{Passphrase: testPass, Peer: in})
		if err != nil || got != want {
			t.Errorf("peer %q -> %q, %v; want %q", in, got, err, want)
		}
	}
	if n := truncateName(strings.Repeat("é", 100)); len(n) > maxNameLen || !strings.HasPrefix(strings.Repeat("é", 100), n) {
		t.Errorf("truncateName broke a rune: %q", n)
	}
}
