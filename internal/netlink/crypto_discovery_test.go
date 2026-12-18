package netlink

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func cipherPair(t *testing.T) (*cipherState, *cipherState) {
	t.Helper()
	key := bytes.Repeat([]byte{7}, 32)
	a, err := newCipherState(key)
	if err != nil {
		t.Fatal(err)
	}
	b, err := newCipherState(key)
	if err != nil {
		t.Fatal(err)
	}
	return a, b
}

func splitFrame(t *testing.T, f []byte) ([4]byte, []byte) {
	t.Helper()
	var h [4]byte
	copy(h[:], f[:4])
	n, err := frameLen(h, maxFrameLen)
	if err != nil || n != len(f)-4 {
		t.Fatalf("bad frame length %d (len %d): %v", n, len(f), err)
	}
	return h, append([]byte(nil), f[4:]...)
}

func TestCipherRoundTripAndOrder(t *testing.T) {
	tx, rx := cipherPair(t)
	var buf []byte
	var err error
	for i := 0; i < 3; i++ {
		buf, err = tx.appendFrame(buf, frameApp, []byte{byte(i), 'x'})
		if err != nil {
			t.Fatal(err)
		}
	}
	// Three frames back to back in one buffer, opened in order.
	for i := 0; i < 3; i++ {
		h, ct := splitFrame(t, buf[:4+1+2+tagLen])
		buf = buf[4+1+2+tagLen:]
		kind, p, err := rx.open(h, ct)
		if err != nil || kind != frameApp || !bytes.Equal(p, []byte{byte(i), 'x'}) {
			t.Fatalf("frame %d: kind %d payload %v err %v", i, kind, p, err)
		}
	}

	// Out-of-order delivery fails (nonces are implicit counters).
	tx2, rx2 := cipherPair(t)
	f1, _ := tx2.appendFrame(nil, framePing, nil)
	f2, _ := tx2.appendFrame(nil, framePing, nil)
	_ = f1
	h, ct := splitFrame(t, f2)
	if _, _, err := rx2.open(h, ct); !errors.Is(err, errAuth) {
		t.Fatalf("out-of-order frame accepted: %v", err)
	}

	// Per-direction keys: a frame sealed with one key does not open with another.
	other, _ := newCipherState(bytes.Repeat([]byte{8}, 32))
	tx3, _ := cipherPair(t)
	f3, _ := tx3.appendFrame(nil, frameApp, []byte("hi"))
	h, ct = splitFrame(t, f3)
	if _, _, err := other.open(h, ct); !errors.Is(err, errAuth) {
		t.Fatal("frame opened under the wrong key")
	}

	if _, err := tx.appendFrame(nil, frameApp, make([]byte, maxPayload+1)); !errors.Is(err, errTooLarge) {
		t.Fatalf("oversized payload: %v", err)
	}
}

func TestNonceCounterNeverWraps(t *testing.T) {
	c, _ := cipherPair(t)
	c.lo = ^uint64(0)
	n, err := c.next()
	if err != nil || !bytes.Equal(n, append(make([]byte, 4), bytes.Repeat([]byte{0xFF}, 8)...)) {
		t.Fatalf("nonce %x err %v", n, err)
	}
	if c.hi != 1 || c.lo != 0 {
		t.Fatalf("carry into high word failed: hi=%d lo=%d", c.hi, c.lo)
	}
	c.hi, c.lo = ^uint32(0), ^uint64(0)
	if _, err := c.next(); err != nil { // last nonce is still usable
		t.Fatal(err)
	}
	if _, err := c.next(); !errors.Is(err, errNonceExhaust) {
		t.Fatalf("counter wrapped instead of failing: %v", err)
	}
	if _, err := c.appendFrame(nil, framePing, nil); !errors.Is(err, errNonceExhaust) {
		t.Fatalf("appendFrame after exhaustion: %v", err)
	}
}

func TestBeaconAuth(t *testing.T) {
	key := bytes.Repeat([]byte{1}, 32)
	mac := hmac.New(sha256.New, key)
	var tagBuf [sha256.Size]byte
	id := randomID(t)
	var pkt [beaconLen]byte
	buildBeacon(&pkt, mac, id, 24800, 42)

	gid, port, seq, ok := parseBeacon(pkt[:], mac, &tagBuf)
	if !ok || gid != id || port != 24800 || seq != 42 {
		t.Fatalf("round trip: ok=%v port=%d seq=%d", ok, port, seq)
	}
	stranger := hmac.New(sha256.New, bytes.Repeat([]byte{2}, 32))
	if _, _, _, ok := parseBeacon(pkt[:], stranger, &tagBuf); ok {
		t.Fatal("beacon accepted under a different passphrase key")
	}
	for i := range beaconLen {
		bad := pkt
		bad[i] ^= 0x10
		if _, _, _, ok := parseBeacon(bad[:], mac, &tagBuf); ok {
			t.Fatalf("tampered byte %d accepted", i)
		}
	}
	if _, _, _, ok := parseBeacon(pkt[:beaconLen-1], mac, &tagBuf); ok {
		t.Fatal("truncated beacon accepted")
	}
	if _, _, _, ok := parseBeacon(append(pkt[:], 0), mac, &tagBuf); ok {
		t.Fatal("padded beacon accepted")
	}
	if bytes.Contains(pkt[:], []byte(testPass)) {
		t.Fatal("passphrase in beacon")
	}

	var st seqTracker
	if !st.accept(id, 5) || st.accept(id, 5) || st.accept(id, 4) || !st.accept(id, 6) {
		t.Fatal("seq tracker does not reject replays")
	}
	for i := 0; i < 3*maxSeqPeers; i++ {
		st.accept(randomID(t), 1)
	}
	if len(st.m) > maxSeqPeers {
		t.Fatalf("seq tracker grew to %d", len(st.m))
	}
}

func TestDirectedBroadcast(t *testing.T) {
	cases := []struct {
		cidr, want string
	}{
		{"192.168.1.23/24", "192.168.1.255"},
		{"10.1.2.3/8", "10.255.255.255"},
		{"172.16.5.4/20", "172.16.15.255"},
		{"169.254.3.4/16", "169.254.255.255"},
		{"10.0.0.1/32", ""},
		{"10.0.0.1/31", ""},
		{"fe80::1/64", ""},
	}
	for _, c := range cases {
		ip, ipn, err := net.ParseCIDR(c.cidr)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := directedBroadcast(ip, ipn.Mask)
		if c.want == "" {
			if ok {
				t.Errorf("%s: got %v, want none", c.cidr, got)
			}
			continue
		}
		if !ok || got.String() != c.want {
			t.Errorf("%s: got %v, want %s", c.cidr, got, c.want)
		}
		// 16-byte (IPv4-in-IPv6) masks as some platforms report them.
		m16 := append(net.IP(make([]byte, 12)), ipn.Mask...)
		if got, ok := directedBroadcast(ip.To16(), net.IPMask(m16)); !ok || got.String() != c.want {
			t.Errorf("%s with 16-byte mask: got %v", c.cidr, got)
		}
	}
	d := broadcastDests(24801)
	if len(d) == 0 || !d[0].IP.Equal(net.IPv4bcast) || d[0].Port != 24801 {
		t.Fatalf("broadcastDests: %v", d)
	}
}

func TestDiscoveryConnects(t *testing.T) {
	var destA, destB, destC atomic.Pointer[string]
	empty := ""
	destA.Store(&empty)
	destB.Store(&empty)
	destC.Store(&empty)
	mk := func(p *atomic.Pointer[string]) tuning {
		tu := testTuning()
		tu.udpAddr = "127.0.0.1:0"
		tu.beaconDests = func() []string {
			if s := *p.Load(); s != "" {
				return []string{s}
			}
			return nil
		}
		return tu
	}
	a, la := startLink(t, "ay", Config{Discovery: true}, mk(&destA))
	b, lb := startLink(t, "bee", Config{Discovery: true}, mk(&destB))
	// A stranger with another passphrase beacons at A; A must ignore it.
	c, _ := startLink(t, "stranger", Config{Discovery: true, Passphrase: "another passphrase"}, mk(&destC))
	ua, ub := a.udp.LocalAddr().String(), b.udp.LocalAddr().String()
	destA.Store(&ub)
	destB.Store(&ua)
	destC.Store(&ua)

	sa := nextSession(t, a, 5*time.Second)
	sb := nextSession(t, b, 5*time.Second)
	exchange(t, sa, sb)
	want := a.id
	if bytes.Compare(b.id[:], a.id[:]) < 0 {
		want = b.id
	}
	if got := a.current().dialerID; got != want {
		t.Fatal("discovery dial was not made by the smaller NodeID")
	}
	time.Sleep(300 * time.Millisecond) // several stranger beacons
	for _, lg := range []*logBuf{la, lb} {
		if lg.contains("passphrase mismatch") {
			t.Fatal("a node dialed the stranger or vice versa")
		}
	}
	if strings.Contains(la.String(), "found peer node "+hexPrefix(c.id)) {
		t.Fatal("stranger beacon was accepted")
	}
	select {
	case <-c.Sessions():
		t.Fatal("stranger got a session")
	default:
	}
}

func hexPrefix(id nodeID) string {
	const digits = "0123456789abcdef"
	var b [8]byte
	for i := 0; i < 4; i++ {
		b[2*i] = digits[id[i]>>4]
		b[2*i+1] = digits[id[i]&0xF]
	}
	return string(b[:])
}
