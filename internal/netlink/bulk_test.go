package netlink

import (
	"bufio"
	"encoding/binary"
	"errors"
	"net"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RAIZ44/crossdesk/internal/proto"
)

// throttledConn limits write throughput (a slow Wi-Fi link) and honors the
// write deadline the way a real socket does: it returns the bytes written so
// far with a timeout error.
type throttledConn struct {
	net.Conn
	rate int // bytes/s
	mu   sync.Mutex
	wd   time.Time
}

func (c *throttledConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	c.wd = t
	c.mu.Unlock()
	return c.Conn.SetWriteDeadline(t)
}

func (c *throttledConn) SetDeadline(t time.Time) error {
	c.mu.Lock()
	c.wd = t
	c.mu.Unlock()
	return c.Conn.SetDeadline(t)
}

func (c *throttledConn) Write(b []byte) (int, error) {
	n := 0
	for n < len(b) {
		k := min(4096, len(b)-n)
		c.mu.Lock()
		wd := c.wd
		c.mu.Unlock()
		sl := time.Duration(float64(k) / float64(c.rate) * float64(time.Second))
		if !wd.IsZero() && time.Now().Add(sl).After(wd) {
			return n, os.ErrDeadlineExceeded
		}
		time.Sleep(sl)
		w, err := c.Conn.Write(b[n : n+k])
		n += w
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// tcpPair returns both ends of a loopback TCP connection.
func tcpPair(t *testing.T) (dialed, accepted net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ch := make(chan net.Conn, 1)
	go func() {
		c, _ := ln.Accept()
		ch <- c
	}()
	d, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	a := <-ch
	if a == nil {
		t.Fatal("accept failed")
	}
	t.Cleanup(func() { _ = d.Close(); _ = a.Close() })
	return d, a
}

// hsPair runs a real handshake over loopback TCP. wrapDialer (optional)
// wraps the dialer's connection, e.g. to throttle it.
func hsPair(t *testing.T, wrapDialer func(net.Conn) net.Conn) (dc, lc net.Conn, dbr, lbr *bufio.Reader, dres, lres *hsResult) {
	t.Helper()
	dc, lc = tcpPair(t)
	if wrapDialer != nil {
		dc = wrapDialer(dc)
	}
	master, err := deriveMaster(testPass, testTuning().kdfIter)
	if err != nil {
		t.Fatal(err)
	}
	dbr, lbr = bufio.NewReaderSize(dc, readBufSize), bufio.NewReaderSize(lc, readBufSize)
	type r struct {
		res *hsResult
		err error
	}
	ch := make(chan r, 1)
	go func() {
		res, err := handshake(lc, lbr, false, hsConfig{master: master, id: randomID(t), name: "L", timeout: 3 * time.Second})
		ch <- r{res, err}
	}()
	dres, err = handshake(dc, dbr, true, hsConfig{master: master, id: randomID(t), name: "D", timeout: 3 * time.Second})
	if err != nil {
		t.Fatalf("dialer handshake: %v", err)
	}
	lr := <-ch
	if lr.err != nil {
		t.Fatalf("listener handshake: %v", lr.err)
	}
	return dc, lc, dbr, lbr, dres, lr.res
}

// sessionPair returns two started sessions talking over loopback TCP; the
// first one's writes go through wrap (if set).
func sessionPair(t *testing.T, tu tuning, wrap func(net.Conn) net.Conn) (snd, rcv *session, lb *logBuf) {
	t.Helper()
	dc, lc, dbr, lbr, dres, lres := hsPair(t, wrap)
	lb = &logBuf{}
	snd = newSession(dc, dbr, dres, &tu, lb.logf)
	rcv = newSession(lc, lbr, lres, &tu, lb.logf)
	var wg sync.WaitGroup
	snd.start(&wg)
	rcv.start(&wg)
	t.Cleanup(func() {
		_ = snd.Close()
		_ = rcv.Close()
		wg.Wait()
		if t.Failed() {
			t.Logf("--- session log ---\n%s", lb)
		}
	})
	return snd, rcv, lb
}

// A 4 MiB clipboard on a slow link must not hold input back: keystrokes sent
// during the transfer arrive within about one chunk's transmission time, all
// mouse motion arrives (coalesced, total preserved), the session survives
// with the short test heartbeat, and the clipboard is reassembled intact.
func TestClipboardChunkedInterleavesInput(t *testing.T) {
	const rate = 4 << 20 // bytes/s: a 4 MiB clipboard takes ~1s
	tu := testTuning()   // dead timeout 400ms, write stall 400ms
	snd, rcv, _ := sessionPair(t, tu, func(c net.Conn) net.Conn { return &throttledConn{Conn: c, rate: rate} })

	var sb strings.Builder
	for i := 0; sb.Len() < proto.MaxText-64; i++ {
		sb.WriteString("line ")
		sb.WriteString(time.Duration(i).String())
		sb.WriteByte('\n')
	}
	clip := sb.String()

	type keyRx struct {
		hid uint16
		at  time.Time
	}
	keys := make(chan keyRx, 4096)
	clipAt := make(chan time.Time, 1)
	var motion float64
	var clipOK bool
	rxDone := make(chan struct{})
	go func() {
		defer close(rxDone)
		for {
			m, err := rcv.Recv()
			if err != nil {
				return
			}
			switch m.Type {
			case proto.TMouseMove:
				motion += m.DX
			case proto.TKey:
				keys <- keyRx{m.HID, time.Now()}
				if m.HID == 0xFFFF {
					return
				}
			case proto.TClipboard:
				clipOK = m.Text == clip
				clipAt <- time.Now()
			}
		}
	}()

	t0 := time.Now()
	if err := snd.Send(proto.Message{Type: proto.TEnter, Frac: 0.5}); err != nil {
		t.Fatal(err)
	}
	if err := snd.Send(proto.Message{Type: proto.TClipboard, Text: clip}); err != nil {
		t.Fatal(err)
	}
	sentAt := map[uint16]time.Time{}
	moves := 0
	var clipDone time.Time
	for hid := uint16(1); clipDone.IsZero(); {
		if time.Since(t0) > 15*time.Second {
			t.Fatal("clipboard never arrived")
		}
		for i := 0; i < 10; i++ { // ~1 kHz mouse
			s0 := time.Now()
			if err := snd.Send(proto.Message{Type: proto.TMouseMove, DX: 1}); err != nil {
				t.Fatalf("Send move: %v", err)
			}
			if d := time.Since(s0); d > 20*time.Millisecond {
				t.Fatalf("Send blocked for %v", d)
			}
			moves++
			time.Sleep(time.Millisecond)
		}
		sentAt[hid] = time.Now()
		if err := snd.Send(proto.Message{Type: proto.TKey, HID: hid, Down: true}); err != nil {
			t.Fatalf("Send key: %v", err)
		}
		hid++
		select {
		case clipDone = <-clipAt:
		default:
		}
	}
	_ = snd.Send(proto.Message{Type: proto.TKey, HID: 0xFFFF})
	select {
	case <-rxDone:
	case <-time.After(5 * time.Second):
		t.Fatal("receiver did not finish")
	}
	close(keys)
	var worst time.Duration
	n := 0
	for k := range keys {
		if k.hid == 0xFFFF {
			continue
		}
		n++
		if d := k.at.Sub(sentAt[k.hid]); d > worst {
			worst = d
		}
	}
	t.Logf("clipboard took %v; %d keys during transfer, worst key latency %v; %d moves", clipDone.Sub(t0), n, worst, moves)
	if !clipOK {
		t.Fatal("clipboard corrupted in reassembly")
	}
	if n < 20 {
		t.Fatalf("only %d keys sent during the transfer; link too fast for a meaningful test", n)
	}
	// One 16 KiB chunk at 4 MiB/s is ~4ms; the old FIFO made input wait for
	// the whole transfer (~1s). Leave generous room for -race and CI noise.
	if worst > 250*time.Millisecond {
		t.Fatalf("input waited %v behind bulk data", worst)
	}
	if motion != float64(moves) {
		t.Fatalf("motion lost in coalescing: got %v, want %d", motion, moves)
	}
	if snd.isDone() || rcv.isDone() {
		t.Fatal("session died during the transfer")
	}
}

// A newer clipboard replaces a pending one and abandons one in flight: on a
// slow link only the newest arrives, and quickly.
func TestNewerClipboardSupersedesOlder(t *testing.T) {
	tu := testTuning()
	snd, rcv, _ := sessionPair(t, tu, func(c net.Conn) net.Conn { return &throttledConn{Conn: c, rate: 1 << 20} })
	clips := []string{strings.Repeat("a", 2<<20), strings.Repeat("b", 1<<20), "final"}
	t0 := time.Now()
	for _, c := range clips {
		if err := snd.Send(proto.Message{Type: proto.TClipboard, Text: c}); err != nil {
			t.Fatal(err)
		}
	}
	m := recvTimeout(t, rcv, 3*time.Second)
	if m.Type != proto.TClipboard || m.Text != "final" {
		t.Fatalf("got %v of %d bytes, want the newest clipboard", m.Type, len(m.Text))
	}
	if el := time.Since(t0); el > time.Second {
		t.Fatalf("newest clipboard took %v: the abandoned one was still sent", el)
	}
	// Nothing else follows: the older clipboards were dropped, not queued.
	_ = snd.Send(proto.Message{Type: proto.TReleaseAll})
	if m := recvTimeout(t, rcv, 2*time.Second); m.Type != proto.TReleaseAll {
		t.Fatalf("unexpected %v after the newest clipboard", m.Type)
	}
}

// The bulk path is flow controlled: without acknowledgements at most
// bulkWindow chunks are in flight, high-priority frames still flow, and an
// ack releases the next chunks.
func TestBulkFlowControlWindow(t *testing.T) {
	tu := testTuning()
	tu.deadTimeout = 5 * time.Second // the fake neither pings nor pongs
	b, _ := startLink(t, "bee", Config{}, tu)
	f := dialFake(t, addrOf(b), testPass)
	sb := nextSession(t, b, 3*time.Second)

	type frame struct {
		kind byte
		p    []byte
	}
	frames := make(chan frame, 1024)
	go func() {
		for {
			kind, p, err := readFrame(f.br, f.hs.recv, maxFrameLen)
			if err != nil {
				close(frames)
				return
			}
			if kind != framePing {
				frames <- frame{kind, append([]byte(nil), p...)}
			}
		}
	}()
	next := func(timeout time.Duration) (frame, bool) {
		select {
		case fr, ok := <-frames:
			return fr, ok
		case <-time.After(timeout):
			return frame{}, false
		}
	}

	clip := proto.Message{Type: proto.TClipboard, Text: strings.Repeat("q", 1<<20)}
	total := uint32(len(proto.Marshal(clip)))
	if err := sb.Send(clip); err != nil {
		t.Fatal(err)
	}
	var id uint32
	off := uint32(0)
	expectChunk := func(i int) {
		t.Helper()
		fr, ok := next(time.Second)
		if !ok || fr.kind != frameChunk {
			t.Fatalf("chunk %d: got kind %d ok=%v", i, fr.kind, ok)
		}
		gid, gtotal, goff := binary.BigEndian.Uint32(fr.p[0:4]), binary.BigEndian.Uint32(fr.p[4:8]), binary.BigEndian.Uint32(fr.p[8:12])
		if i == 0 {
			id = gid
		}
		if gid != id || gtotal != total || goff != off || len(fr.p)-chunkHdrLen != bulkChunk {
			t.Fatalf("chunk %d header: id %d total %d off %d len %d", i, gid, gtotal, goff, len(fr.p)-chunkHdrLen)
		}
		off += bulkChunk
	}
	for i := 0; i < bulkWindow; i++ {
		expectChunk(i)
	}
	// Window full: no more chunks, but input still gets through at once.
	key := proto.Message{Type: proto.TKey, HID: 0x2C, Down: true}
	if err := sb.Send(key); err != nil {
		t.Fatal(err)
	}
	fr, ok := next(500 * time.Millisecond)
	if !ok || fr.kind != frameApp {
		t.Fatalf("expected the key frame while the window is full, got kind %d ok=%v", fr.kind, ok)
	}
	if m, err := proto.Unmarshal(fr.p); err != nil || !reflect.DeepEqual(m, key) {
		t.Fatalf("key frame: %+v %v", m, err)
	}
	if fr, ok := next(200 * time.Millisecond); ok {
		t.Fatalf("frame kind %d sent beyond the window without an ack", fr.kind)
	}
	// Acknowledge everything so far: the next window follows.
	ack, err := f.hs.send.appendFrame(nil, frameAck, binary.BigEndian.AppendUint32(nil, bulkWindow))
	if err != nil {
		t.Fatal(err)
	}
	f.write(t, ack)
	for i := bulkWindow; i < 2*bulkWindow; i++ {
		expectChunk(i)
	}
	if fr, ok := next(200 * time.Millisecond); ok {
		t.Fatalf("frame kind %d sent beyond the second window", fr.kind)
	}
	if sb.(*session).isDone() {
		t.Fatal("session closed")
	}
}

func unstartedSession(t *testing.T) (*session, *logBuf) {
	t.Helper()
	c1, c2 := net.Pipe()
	t.Cleanup(func() { _ = c1.Close(); _ = c2.Close() })
	tu := testTuning()
	lb := &logBuf{}
	return newSession(c1, bufio.NewReader(c1), &hsResult{}, &tu, lb.logf), lb
}

func TestSendCoalescesMotionAndQueuesBulkSeparately(t *testing.T) {
	s, _ := unstartedSession(t) // no writer: everything stays queued
	for i := 0; i < 1000; i++ {
		if err := s.Send(proto.Message{Type: proto.TMouseMove, DX: 1, DY: -0.5}); err != nil {
			t.Fatal(err)
		}
	}
	if len(s.hi) != 1 || s.hi[0].m.DX != 1000 || s.hi[0].m.DY != -500 {
		t.Fatalf("moves not merged: %d queued, first %+v", len(s.hi), s.hi[0].m)
	}
	// Order-relevant messages are never merged or skipped over.
	seq := []proto.Message{
		{Type: proto.TKey, HID: 4, Down: true},
		{Type: proto.TMouseMove, DX: 2},
		{Type: proto.TMouseMove, DX: 3},
		{Type: proto.TScroll, DY: 120},
		{Type: proto.TScroll, DY: 120},
		{Type: proto.TMouseMove, DX: 1},
		{Type: proto.TClipboard, Text: "old"},
		{Type: proto.TClipboard, Text: "new"},
		{Type: proto.TKey, HID: 4},
	}
	for _, m := range seq {
		if err := s.Send(m); err != nil {
			t.Fatal(err)
		}
	}
	want := []proto.Message{
		{Type: proto.TMouseMove, DX: 1000, DY: -500},
		{Type: proto.TKey, HID: 4, Down: true},
		{Type: proto.TMouseMove, DX: 5},
		{Type: proto.TScroll, DY: 240},
		{Type: proto.TMouseMove, DX: 1},
		{Type: proto.TKey, HID: 4},
	}
	if len(s.hi) != len(want) {
		t.Fatalf("queued %d high-priority messages, want %d", len(s.hi), len(want))
	}
	for i, w := range want {
		if !reflect.DeepEqual(s.hi[i].m, w) {
			t.Fatalf("queue[%d] = %+v, want %+v", i, s.hi[i].m, w)
		}
	}
	if m, err := proto.Unmarshal(s.clip); err != nil || m.Text != "new" {
		t.Fatalf("bulk slot holds %q (%v), want only the newest clipboard", m.Text, err)
	}
}

func TestSendQueueOverflowClosesWithoutBlocking(t *testing.T) {
	s, lb := unstartedSession(t)
	t0 := time.Now()
	var err error
	for i := 0; i <= hiQueueMax && err == nil; i++ {
		err = s.Send(proto.Message{Type: proto.TKey, HID: 4, Down: i%2 == 0})
	}
	if !errors.Is(err, ErrClosed) || !s.isDone() {
		t.Fatalf("overflow: err %v done %v", err, s.isDone())
	}
	if el := time.Since(t0); el > time.Second {
		t.Fatalf("overflow took %v", el)
	}
	if !lb.contains("overflow") {
		t.Fatalf("reason not logged: %s", lb)
	}
}

func TestChunkReassembly(t *testing.T) {
	chunk := func(id, total, off uint32, data string) []byte {
		b := binary.BigEndian.AppendUint32(nil, id)
		b = binary.BigEndian.AppendUint32(b, total)
		b = binary.BigEndian.AppendUint32(b, off)
		return append(b, data...)
	}
	s, _ := unstartedSession(t)
	if full, err := s.onChunk(chunk(1, 6, 0, "abc")); err != nil || full != nil {
		t.Fatalf("first chunk: %q %v", full, err)
	}
	// A new message (offset 0) discards the abandoned partial one.
	if full, err := s.onChunk(chunk(2, 4, 0, "wx")); err != nil || full != nil {
		t.Fatalf("restart: %q %v", full, err)
	}
	if full, err := s.onChunk(chunk(2, 4, 2, "yz")); err != nil || string(full) != "wxyz" {
		t.Fatalf("complete: %q %v", full, err)
	}
	if s.chunksIn != 3 || !s.ackDue {
		t.Fatalf("chunks not acknowledged: in=%d due=%v", s.chunksIn, s.ackDue)
	}
	bad := map[string][][]byte{
		"short header":    {[]byte{1, 2, 3}},
		"zero size":       {chunk(3, 0, 0, "")},
		"oversized":       {chunk(3, maxPayload+1, 0, "x")},
		"no start":        {chunk(3, 4, 2, "zz")},
		"gap":             {chunk(3, 6, 0, "ab"), chunk(3, 6, 3, "cd")},
		"other id":        {chunk(3, 6, 0, "ab"), chunk(4, 6, 2, "cd")},
		"size changed":    {chunk(3, 6, 0, "ab"), chunk(3, 7, 2, "cd")},
		"overrun":         {chunk(3, 3, 0, "ab"), chunk(3, 3, 2, "cd")},
		"overrun at once": {chunk(3, 1, 0, "ab")},
	}
	for name, seq := range bad {
		s, _ := unstartedSession(t)
		var err error
		for _, c := range seq {
			if _, err = s.onChunk(c); err != nil {
				break
			}
		}
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
