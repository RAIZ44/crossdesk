package netlink

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/RAIZ44/crossdesk/internal/proto"
)

// ErrClosed is returned (possibly wrapped with the reason) by Send and Recv
// once a session has ended. errors.Is(err, ErrClosed) holds for every
// session-ended error.
var ErrClosed = errors.New("netlink: session closed")

// Outgoing traffic has two priorities so input never queues behind bulk
// data:
//
//   - high: every message except Clipboard, plus pings, pongs and chunk
//     acks. Consecutive MouseMove (and Scroll) messages that are still
//     waiting for the writer are merged by summing DX/DY, so a backed-up
//     queue carries the same total motion in fewer frames instead of growing.
//     Send never blocks.
//   - bulk: Clipboard messages. Only the newest matters, so the queue holds
//     one message: a newer clipboard replaces a pending one and also
//     abandons one that is part-way through transmission. The writer sends
//     it as frameChunk frames of at most bulkChunk bytes and interleaves
//     them with high-priority frames: each write carries everything
//     high-priority that is pending plus at most one chunk.
//
// The kernel's socket buffer would otherwise hold megabytes of clipboard
// ahead of the next keystroke, so bulk data is also flow controlled: the
// receiver acknowledges chunk frames (frameAck) and at most bulkWindow
// unacknowledged chunks are in flight. Input therefore waits behind at most
// bulkWindow*bulkChunk bytes of clipboard (64 KiB: ~25 ms at 20 Mbit/s).
//
// Chunk payload: id u32 | total u32 | offset u32 | data (big-endian).
// id changes with every bulk message; offset 0 starts a message, so a
// receiver drops any partial message when a new one begins. The receiver
// reassembles and Recv returns the complete proto.Message; chunks never
// surface. Ack payload: u32 count of chunk frames received (wrapping).
//
// Because input overtakes bulk data, the application may queue its own
// clipboard while the peer's is still arriving (e.g. the user copied on the
// controlled machine and crossed back before a large clipboard from the
// controller had finished). The local one was read later and is the newer,
// so an incoming bulk message that completes after a local Clipboard was
// queued during its reception is dropped instead of overwriting it; the
// peer receives the local one. (In FIFO order the peer's clipboard would
// have been applied first and then replaced by the local copy, so both
// machines end up with the same text either way.)
const (
	hiQueueMax   = 4096     // pending high-priority messages; beyond this the peer is stalled
	inQueueLen   = 256      // decoded messages waiting for Recv
	readBufSize  = 32 << 10 // bufio size for the socket
	bulkChunk    = 16 << 10 // clipboard bytes per chunk frame (<= 32 KiB)
	bulkWindow   = 4        // unacknowledged chunk frames in flight
	chunkHdrLen  = 12
	keepBufBytes = 256 << 10 // drop buffers that grew larger (e.g. after a big Hello)
	keepAlive    = 15 * time.Second
)

// outMsg is a queued high-priority message. p is the marshaled payload,
// except for coalescible kinds (MouseMove, Scroll) which are marshaled by
// the writer after merging.
type outMsg struct {
	m proto.Message
	p []byte
}

func coalescible(t proto.Type) bool { return t == proto.TMouseMove || t == proto.TScroll }

// session implements Session over one authenticated TCP connection.
//
// Goroutines: readLoop owns br/recvCS, the read deadline and chunk
// reassembly; writeLoop owns sendCS, the write deadline, heartbeat pings and
// the bulk transfer in progress. Both exit once the connection is closed.
// Send and readLoop hand work to writeLoop through the fields under qmu and
// a wake-up on wake.
type session struct {
	conn   net.Conn
	br     *bufio.Reader
	sendCS *cipherState
	recvCS *cipherState
	t      *tuning
	logf   func(string, ...any)

	peerID   nodeID
	dialerID nodeID
	peerName string
	remote   string
	started  time.Time

	streamSecret   [32]byte
	transcriptHash [32]byte
	peerPort       uint16
	streamCtx      context.Context
	streamCancel   context.CancelFunc
	streamMu       sync.Mutex
	streamConns    map[net.Conn]struct{} // includes streams still authenticating
	streamNonces   map[[32]byte]bool     // false while confirming, true once authenticated
	streams        chan Stream

	qmu         sync.Mutex
	hi          []outMsg // high-priority messages, oldest first
	clip        []byte   // newest bulk payload not yet started (nil = none)
	pongDue     bool
	ackDue      bool
	chunksIn    uint32 // chunk frames received (to acknowledge)
	chunksAcked uint32 // chunk frames the peer has acknowledged
	clipQueued  uint32 // local Clipboard messages queued so far (wrapping)
	wake        chan struct{}

	in   chan proto.Message
	done chan struct{}

	once  sync.Once
	err   error // written once before done is closed
	local bool  // closed by our own Close

	// readLoop-only state
	lastRefresh time.Time
	badMsgs     int
	asm         []byte // bulk message being reassembled (nil = none)
	asmID       uint32
	asmTotal    int
	asmClipSeq  uint32 // clipQueued when the message's first chunk arrived
}

func newSession(conn net.Conn, br *bufio.Reader, hs *hsResult, t *tuning, logf func(string, ...any)) *session {
	streamCtx, streamCancel := context.WithCancel(context.Background())
	return &session{
		conn:           conn,
		br:             br,
		sendCS:         hs.send,
		recvCS:         hs.recv,
		t:              t,
		logf:           logf,
		peerID:         hs.peerID,
		dialerID:       hs.dialerID,
		peerName:       hs.peerName,
		remote:         conn.RemoteAddr().String(),
		started:        time.Now(),
		streamSecret:   hs.streamSecret,
		transcriptHash: hs.transcriptHash,
		peerPort:       hs.peerPort,
		streamCtx:      streamCtx,
		streamCancel:   streamCancel,
		streamConns:    make(map[net.Conn]struct{}),
		streamNonces:   make(map[[32]byte]bool),
		streams:        make(chan Stream),
		wake:           make(chan struct{}, 1),
		in:             make(chan proto.Message, inQueueLen),
		done:           make(chan struct{}),
	}
}

// start launches the I/O goroutines, accounted in wg.
func (s *session) start(wg *sync.WaitGroup) {
	wg.Add(2)
	go s.readLoop(wg)
	go s.writeLoop(wg)
}

func (s *session) label() string {
	if s.peerName != "" {
		return fmt.Sprintf("%q (%s)", s.peerName, s.remote)
	}
	return s.remote
}

// closeWith ends the session exactly once. reason is recorded for Send/Recv
// and logged unless the close was local.
func (s *session) closeWith(reason error, local bool) {
	s.once.Do(func() {
		if local {
			s.err = ErrClosed
		} else {
			s.err = fmt.Errorf("%w: %v", ErrClosed, reason)
		}
		s.local = local
		close(s.done)
		s.closeStreams()
		_ = s.conn.Close()
		if !local && reason != nil {
			s.logf("session with %s ended: %v", s.label(), reason)
		}
	})
}

func (s *session) isDone() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// closedErr must only be called once done is closed.
func (s *session) closedErr() error {
	<-s.done
	return s.err
}

// kick wakes the writer.
func (s *session) kick() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Send queues m for transmission and never blocks. Clipboard messages go to
// the bulk queue (replacing any older pending clipboard); everything else to
// the high-priority queue, where a MouseMove/Scroll right behind a pending
// one of the same type is merged into it. A stalled peer is detected by the
// writer (no write progress for writeStall) and, as a backstop, by the
// high-priority queue reaching hiQueueMax messages; either closes the
// session.
func (s *session) Send(m proto.Message) error {
	if s.isDone() {
		return s.closedErr()
	}
	var p []byte
	if !coalescible(m.Type) {
		p = proto.Marshal(m)
		if len(p) > maxPayload {
			return errTooLarge
		}
	}
	s.qmu.Lock()
	switch n := len(s.hi); {
	case m.Type == proto.TClipboard:
		s.clip = p
		s.clipQueued++
	case coalescible(m.Type) && n > 0 && s.hi[n-1].m.Type == m.Type:
		s.hi[n-1].m.DX += m.DX
		s.hi[n-1].m.DY += m.DY
	case n >= hiQueueMax:
		s.qmu.Unlock()
		s.closeWith(fmt.Errorf("send queue overflow (%d messages pending; peer stalled)", n), false)
		return s.closedErr()
	default:
		s.hi = append(s.hi, outMsg{m: m, p: p})
	}
	s.qmu.Unlock()
	s.kick()
	return nil
}

// Recv returns the next application message. Messages that arrived before
// the peer went away are still returned; after a local Close, Recv fails
// immediately.
func (s *session) Recv() (proto.Message, error) {
	select {
	case m := <-s.in:
		if !s.isDone() || !s.local {
			return m, nil
		}
		return proto.Message{}, s.closedErr()
	case <-s.done:
	}
	if !s.local {
		select {
		case m := <-s.in:
			return m, nil
		default:
		}
	}
	return proto.Message{}, s.closedErr()
}

func (s *session) Close() error {
	s.closeWith(nil, true)
	return nil
}

func (s *session) Done() <-chan struct{} { return s.done }
func (s *session) PeerName() string      { return s.peerName }
func (s *session) RemoteAddr() string    { return s.remote }

// writeLoop sends heartbeats, all pending high-priority frames and, window
// permitting, one bulk chunk per write, until nothing is left to send.
func (s *session) writeLoop(wg *sync.WaitGroup) {
	defer wg.Done()
	var tick <-chan time.Time
	if s.t.pingInterval > 0 {
		tk := time.NewTicker(s.t.pingInterval)
		defer tk.Stop()
		tick = tk.C
	}
	var (
		buf    = make([]byte, 0, 16<<10)
		chunk  = make([]byte, 0, chunkHdrLen+bulkChunk)
		batch  []outMsg
		cur    []byte // bulk payload being sent (nil = none)
		curID  uint32
		curOff int
		sent   uint32 // chunk frames sent
		ping   bool
	)
	for {
		select {
		case <-s.done:
			return
		case <-s.wake:
		case <-tick:
			ping = true
		}
		for {
			select {
			case <-s.done:
				return
			case <-tick:
				ping = true
			default:
			}
			s.qmu.Lock()
			pong, ack, ackN, acked := s.pongDue, s.ackDue, s.chunksIn, s.chunksAcked
			s.pongDue, s.ackDue = false, false
			batch, s.hi = s.hi, batch[:0]
			if s.clip != nil {
				// Only the newest clipboard matters: abandon the current one.
				cur, s.clip = s.clip, nil
				curID++
				curOff = 0
			}
			s.qmu.Unlock()

			var err error
			buf = buf[:0]
			if pong {
				buf, err = s.sendCS.appendFrame(buf, framePong, nil)
			}
			if ping && err == nil {
				buf, err = s.sendCS.appendFrame(buf, framePing, nil)
			}
			if ack && err == nil {
				buf, err = s.sendCS.appendFrame(buf, frameAck, binary.BigEndian.AppendUint32(chunk[:0], ackN))
			}
			for i := range batch {
				if err != nil {
					break
				}
				p := batch[i].p
				if p == nil {
					p = proto.Marshal(batch[i].m)
				}
				buf, err = s.sendCS.appendFrame(buf, frameApp, p)
			}
			clear(batch) // drop payload references
			inflight := sent - acked
			if err == nil && int32(inflight) < 0 {
				err = errors.New("peer acknowledged bulk data it was never sent")
			}
			if err == nil && cur != nil && inflight < bulkWindow {
				n := min(bulkChunk, len(cur)-curOff)
				chunk = binary.BigEndian.AppendUint32(chunk[:0], curID)
				chunk = binary.BigEndian.AppendUint32(chunk, uint32(len(cur)))
				chunk = binary.BigEndian.AppendUint32(chunk, uint32(curOff))
				chunk = append(chunk, cur[curOff:curOff+n]...)
				buf, err = s.sendCS.appendFrame(buf, frameChunk, chunk)
				sent++
				if curOff += n; curOff == len(cur) {
					cur = nil
				}
			}
			if err != nil {
				s.closeWith(err, false)
				return
			}
			if len(buf) == 0 {
				break // idle, or waiting for chunk acks (readLoop kicks us)
			}
			ping = false
			if err := s.writeAll(buf); err != nil {
				s.closeWith(writeErr(err, s.t.writeStall), false)
				return
			}
			if cap(buf) > keepBufBytes {
				buf = make([]byte, 0, 16<<10)
			}
		}
	}
}

// writeAll writes b, failing only when no byte at all could be written for
// writeStall: a slow but progressing link survives, a peer that stopped
// reading is detected.
func (s *session) writeAll(b []byte) error {
	for len(b) > 0 {
		if err := s.conn.SetWriteDeadline(time.Now().Add(s.t.writeStall)); err != nil {
			return err
		}
		n, err := s.conn.Write(b)
		b = b[n:]
		if err != nil {
			if n > 0 && len(b) > 0 && isTimeout(err) {
				continue // progress was made; give it another window
			}
			return err
		}
	}
	return nil
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func writeErr(err error, stall time.Duration) error {
	if isTimeout(err) {
		return fmt.Errorf("write stalled for %v (peer not reading)", stall)
	}
	return fmt.Errorf("write: %v", err)
}

// touch pushes the read deadline forward. Doing it on every frame would cost
// a timer update per mouse move, so it is throttled to deadTimeout/8; the
// peer is therefore declared dead between 7/8 and 8/8 of deadTimeout after
// the last byte arrived, which is still several ping intervals.
func (s *session) touch() {
	now := time.Now()
	if now.Sub(s.lastRefresh) < s.t.deadTimeout/8 {
		return
	}
	s.lastRefresh = now
	_ = s.conn.SetReadDeadline(now.Add(s.t.deadTimeout))
}

// readFull is io.ReadFull with a deadline refresh before every underlying
// read: any received byte (of any frame kind, including a long bulk
// transfer) counts as liveness, a silent peer does not.
func (s *session) readFull(b []byte) error {
	for off := 0; off < len(b); {
		s.touch()
		n, err := s.br.Read(b[off:])
		off += n
		if err != nil {
			if off == len(b) {
				return nil
			}
			if err == io.EOF && off > 0 {
				return io.ErrUnexpectedEOF
			}
			return err
		}
	}
	return nil
}

func (s *session) readErr(err error) error {
	switch {
	case isTimeout(err):
		return fmt.Errorf("peer timed out (nothing received for %v)", s.t.deadTimeout)
	case errors.Is(err, io.EOF):
		return errors.New("peer closed the connection")
	case errors.Is(err, net.ErrClosed):
		return errors.New("connection closed")
	}
	return fmt.Errorf("read: %v", err)
}

// deliver hands a decoded payload to Recv. It reports false once the
// session is done.
func (s *session) deliver(payload []byte) bool {
	m, err := proto.Unmarshal(payload) // copies strings out of payload
	if err != nil {
		// Authenticated but undecodable: version skew, not an attack. Skip
		// it rather than tear the session down.
		s.badMsgs++
		if s.badMsgs <= 5 {
			s.logf("session with %s: skipping undecodable message: %v", s.label(), err)
		}
		return true
	}
	select {
	case s.in <- m:
		return true
	case <-s.done:
		return false
	}
}

// onChunk adds one bulk chunk to the reassembly buffer and acknowledges it.
// It returns the complete payload once the last chunk has arrived.
func (s *session) onChunk(p []byte) ([]byte, error) {
	if len(p) < chunkHdrLen {
		return nil, errors.New("short bulk chunk")
	}
	id := binary.BigEndian.Uint32(p[0:4])
	total := binary.BigEndian.Uint32(p[4:8])
	off := binary.BigEndian.Uint32(p[8:12])
	data := p[chunkHdrLen:]
	if off == 0 {
		// A new bulk message; any partial one was abandoned by the sender.
		if total == 0 || total > maxPayload {
			return nil, fmt.Errorf("bulk message size %d out of range", total)
		}
		s.asm, s.asmID, s.asmTotal = make([]byte, 0, total), id, int(total)
		s.qmu.Lock()
		s.asmClipSeq = s.clipQueued
		s.qmu.Unlock()
	} else if s.asm == nil || id != s.asmID || int(total) != s.asmTotal || int(off) != len(s.asm) {
		return nil, errors.New("bulk chunk out of sequence")
	}
	if len(s.asm)+len(data) > s.asmTotal {
		return nil, errors.New("bulk chunk overruns its message")
	}
	s.asm = append(s.asm, data...)

	s.qmu.Lock()
	s.chunksIn++
	s.ackDue = true
	superseded := s.clipQueued != s.asmClipSeq
	s.qmu.Unlock()
	s.kick()

	if len(s.asm) < s.asmTotal {
		return nil, nil
	}
	full := s.asm
	s.asm = nil
	if superseded {
		s.logf("session with %s: dropping the peer's clipboard (%d bytes): a newer local one was queued while it arrived", s.label(), len(full))
		return nil, nil
	}
	return full, nil
}

func (s *session) readLoop(wg *sync.WaitGroup) {
	defer wg.Done()
	buf := make([]byte, 4096)
	var hdr [4]byte
	for {
		if err := s.readFull(hdr[:]); err != nil {
			s.closeWith(s.readErr(err), false)
			return
		}
		n, err := frameLen(hdr, maxFrameLen)
		if err != nil {
			s.closeWith(err, false)
			return
		}
		if n > cap(buf) {
			buf = make([]byte, n) // bounded by maxFrameLen above
		}
		ct := buf[:n]
		if err := s.readFull(ct); err != nil {
			s.closeWith(s.readErr(err), false)
			return
		}
		kind, payload, err := s.recvCS.open(hdr, ct)
		if err != nil {
			s.closeWith(fmt.Errorf("%v (tampered or corrupted stream)", err), false)
			return
		}
		switch kind {
		case frameApp:
			if !s.deliver(payload) {
				return
			}
		case frameChunk:
			full, err := s.onChunk(payload)
			if err != nil {
				s.closeWith(err, false)
				return
			}
			if full != nil && !s.deliver(full) {
				return
			}
		case frameAck:
			if len(payload) < 4 {
				s.closeWith(errors.New("short bulk ack"), false)
				return
			}
			s.qmu.Lock()
			s.chunksAcked = binary.BigEndian.Uint32(payload)
			s.qmu.Unlock()
			s.kick()
		case framePing:
			s.qmu.Lock()
			s.pongDue = true
			s.qmu.Unlock()
			s.kick()
		case framePong:
			// Liveness only; the deadline was refreshed by the read.
		case frameConfirm:
			s.closeWith(errors.New("unexpected key-confirmation frame"), false)
			return
		default:
			// Unknown internal kinds are ignored for forward compatibility.
		}
		if cap(buf) > keepBufBytes {
			buf = make([]byte, 4096)
		}
	}
}

// tuneTCP enables TCP_NODELAY (input latency matters far more than packet
// count) and keepalive.
func tuneTCP(c net.Conn) {
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
		_ = tc.SetKeepAlive(true)
		_ = tc.SetKeepAlivePeriod(keepAlive)
	}
}
