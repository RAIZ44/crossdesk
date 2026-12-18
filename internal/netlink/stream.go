package netlink

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"time"
)

const (
	streamData     = 6
	streamFin      = 7
	streamPayload  = 64 << 10
	streamFrameLen = minFrameLen + streamPayload
	// The clear-text session tag identifies the live session, not a node or
	// passphrase. It changes after every reconnect and is covered by confirmation.
	streamHelloLen = 4 + 1 + 8 + hsNonceLen + sha256.Size
	streamNonceOff = 4 + 1 + 8
	streamTagOff   = streamNonceOff + hsNonceLen
	// Remember authenticated incoming nonces for the entire session: accepting
	// a replay would reuse GCM keys/counters. Bound this cache; after exhaustion
	// the peer must reconnect before opening more streams. Invalid confirms do
	// not consume entries, and pending entries are bounded by the handshake limiter.
	maxStreamNonces = 65536
)

var (
	streamMagic      = [4]byte{'M', 'S', 'H', 'S'}
	errStreamSession = errors.New("netlink: stream does not belong to the live peer session")
	errStreamReplay  = errors.New("netlink: stream nonce already used")
)

// stream owns its socket and cipher counters. Only the writer touches sendCS
// and only the reader touches recvCS. Close may interrupt either concurrently.
type stream struct {
	owner          *session
	conn           net.Conn
	br             *bufio.Reader
	id             uint64
	sendCS, recvCS *cipherState
	stall          time.Duration
	done           chan struct{}
	once           sync.Once
	writeMu        sync.Mutex
	writeClosed    bool
	writeBuf       []byte
	readBuf        []byte
	pending        []byte
	eof            bool
}

var _ Stream = (*stream)(nil)
var _ Session = (*session)(nil)

func (s *session) Streams() <-chan Stream { return s.streams }

func (s *session) addStreamConn(c net.Conn) error {
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	if s.isDone() {
		return s.closedErr()
	}
	s.streamConns[c] = struct{}{}
	return nil
}

func (s *session) removeStreamConn(c net.Conn) {
	s.streamMu.Lock()
	delete(s.streamConns, c)
	s.streamMu.Unlock()
}

func (s *session) closeStreams() {
	s.streamCancel()
	s.streamMu.Lock()
	conns := make([]net.Conn, 0, len(s.streamConns))
	for c := range s.streamConns {
		conns = append(conns, c)
	}
	clear(s.streamConns)
	s.streamMu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

func (s *session) OpenStream(ctx context.Context, id uint64) (Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.isDone() {
		return nil, s.closedErr()
	}
	host, _, err := net.SplitHostPort(s.remote)
	if err != nil || s.peerPort == 0 {
		return nil, errors.New("netlink: peer did not advertise a listen address")
	}
	openCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopSession := context.AfterFunc(s.streamCtx, cancel)
	defer stopSession()
	c, err := s.t.dial(openCtx, net.JoinHostPort(host, strconv.Itoa(int(s.peerPort))))
	if err != nil {
		if s.isDone() {
			return nil, s.closedErr()
		}
		return nil, err
	}
	if err := s.addStreamConn(c); err != nil {
		_ = c.Close()
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = c.Close()
			s.removeStreamConn(c)
		}
	}()
	// Cancellation applies to opening, not to the lifetime of a returned stream.
	stopOpen := context.AfterFunc(openCtx, func() { _ = c.Close() })
	defer stopOpen()
	tuneTCP(c)
	deadline := time.Now().Add(s.t.handshakeTimeout)
	if cd, ok := openCtx.Deadline(); ok && cd.Before(deadline) {
		deadline = cd
	}
	if err := c.SetDeadline(deadline); err != nil {
		return nil, err
	}
	var hello [streamHelloLen]byte
	copy(hello[:4], streamMagic[:])
	hello[4] = protoVersion
	binary.BigEndian.PutUint64(hello[5:streamNonceOff], id)
	if _, err := rand.Read(hello[streamNonceOff:streamTagOff]); err != nil {
		return nil, err
	}
	copy(hello[streamTagOff:], s.transcriptHash[:])
	st, err := s.newStream(c, bufio.NewReaderSize(c, readBufSize), hello, true)
	if err == nil {
		err = writeStreamHandshake(c, hello[:])
	}
	if err == nil {
		err = st.confirm(hello[:], true)
	}
	if !stopOpen() || openCtx.Err() != nil {
		err = openCtx.Err()
		if err == nil {
			err = context.Canceled
		}
	}
	if s.isDone() {
		return nil, s.closedErr()
	}
	if err != nil {
		return nil, fmt.Errorf("netlink: open stream: %w", err)
	}
	if err := c.SetDeadline(time.Time{}); err != nil {
		return nil, err
	}
	keep = true
	return st, nil
}

// acceptHandshake dispatches only after admission to the common limiter. It
// reads the magic under the original hello deadline; dispatch never extends
// either the hello deadline or the whole-handshake deadline.
func (l *Link) acceptHandshake(c net.Conn, onHello func()) (*session, *stream, error) {
	if !l.trackConn(c) {
		_ = c.Close()
		return nil, nil, ErrClosed
	}
	defer l.untrackConn(c)
	keep := false
	defer func() {
		if !keep {
			_ = c.Close()
		}
	}()
	tuneTCP(c)
	started := time.Now()
	helloTO := l.t.helloTimeout
	if helloTO <= 0 || helloTO > l.t.handshakeTimeout {
		helloTO = l.t.handshakeTimeout
	}
	if err := c.SetDeadline(started.Add(helloTO)); err != nil {
		return nil, nil, err
	}
	br := bufio.NewReaderSize(c, readBufSize)
	magic, err := br.Peek(4)
	if err != nil {
		return nil, nil, err
	}
	if !bytes.Equal(magic, streamMagic[:]) {
		s, err := l.handshakeSession(c, br, false, onHello, started, nil)
		keep = err == nil
		return s, nil, err
	}
	var hello [streamHelloLen]byte
	if _, err := io.ReadFull(br, hello[:5]); err != nil {
		return nil, nil, err
	}
	if hello[4] != protoVersion {
		return nil, nil, fmt.Errorf("%w: peer speaks v%d, we speak v%d", errVersion, hello[4], protoVersion)
	}
	if _, err := io.ReadFull(br, hello[5:]); err != nil {
		return nil, nil, err
	}
	if onHello != nil {
		onHello()
	}
	if err := c.SetDeadline(started.Add(l.t.handshakeTimeout)); err != nil {
		return nil, nil, err
	}
	s, err := l.streamSession(c.RemoteAddr(), hello[streamTagOff:], started.Add(l.t.handshakeTimeout))
	if err != nil {
		return nil, nil, err
	}
	if err := s.addStreamConn(c); err != nil {
		return nil, nil, err
	}
	defer func() {
		if !keep {
			s.removeStreamConn(c)
		}
	}()
	var nonce [hsNonceLen]byte
	copy(nonce[:], hello[streamNonceOff:streamTagOff])
	if err := s.reserveStreamNonce(nonce); err != nil {
		return nil, nil, err
	}
	defer s.releaseStreamNonce(nonce)
	st, err := s.newStream(c, br, hello, false)
	if err != nil {
		return nil, nil, err
	}
	if err := st.confirm(hello[:], false); err != nil {
		return nil, nil, err
	}
	if s.isDone() {
		return nil, nil, s.closedErr()
	}
	if err := c.SetDeadline(time.Time{}); err != nil {
		return nil, nil, err
	}
	keep = true
	return nil, st, nil
}

// A dialer can open a stream immediately after reading key confirmation,
// before the accepting goroutine has registered that session. Wait for that
// registration without extending the handshake deadline or accepting an old tag.
func (l *Link) streamSession(addr net.Addr, tag []byte, deadline time.Time) (*session, error) {
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	for {
		l.mu.Lock()
		s, changed := l.cur, l.sessionChanged
		l.mu.Unlock()
		if s != nil && !s.isDone() && bytes.Equal(tag, s.transcriptHash[:]) {
			if !sameStreamHost(addr, s.conn.RemoteAddr()) {
				return nil, errStreamSession
			}
			return s, nil
		}
		select {
		case <-changed:
		case <-timer.C:
			return nil, errStreamSession
		case <-l.ctx.Done():
			return nil, ErrClosed
		}
	}
}

func sameStreamHost(a, b net.Addr) bool {
	ah, _, ae := net.SplitHostPort(a.String())
	bh, _, be := net.SplitHostPort(b.String())
	ai, bi := net.ParseIP(ah), net.ParseIP(bh)
	return ae == nil && be == nil && (ah == bh || (ai != nil && bi != nil && ai.Equal(bi)))
}

func (s *session) reserveStreamNonce(nonce [hsNonceLen]byte) error {
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	if _, seen := s.streamNonces[nonce]; seen {
		return errStreamReplay
	}
	if len(s.streamNonces) >= maxStreamNonces {
		return errors.New("netlink: stream nonce limit reached; reconnect the session")
	}
	s.streamNonces[nonce] = false
	return nil
}

func (s *session) releaseStreamNonce(nonce [hsNonceLen]byte) {
	s.streamMu.Lock()
	if !s.streamNonces[nonce] {
		delete(s.streamNonces, nonce)
	}
	s.streamMu.Unlock()
}

func (s *session) newStream(c net.Conn, br *bufio.Reader, hello [streamHelloLen]byte, opener bool) (*stream, error) {
	salt := make([]byte, 0, sha256.Size+hsNonceLen)
	salt = append(salt, s.transcriptHash[:]...)
	salt = append(salt, hello[streamNonceOff:streamTagOff]...)
	// Separate openers too: simultaneous streams opened in opposite directions
	// must not share keys even if their nonces happen to match.
	openerRole := "listener"
	if opener == (s.dialerID != s.peerID) {
		openerRole = "dialer"
	}
	keys := [2][]byte{}
	for i, direction := range []string{"opener->listener", "listener->opener"} {
		key, err := hkdf.Key(sha256.New, s.streamSecret[:], salt, "crossdesk stream "+openerRole+" "+direction, 32)
		if err != nil {
			for _, k := range keys {
				clear(k)
			}
			return nil, err
		}
		keys[i] = key
	}
	defer func() {
		for _, key := range keys {
			clear(key)
		}
	}()
	if !opener {
		keys[0], keys[1] = keys[1], keys[0]
	}
	send, err := newCipherState(keys[0])
	if err != nil {
		return nil, err
	}
	recv, err := newCipherState(keys[1])
	if err != nil {
		return nil, err
	}
	return &stream{
		owner:  s,
		conn:   c,
		br:     br,
		id:     binary.BigEndian.Uint64(hello[5:streamNonceOff]),
		sendCS: send,
		recvCS: recv,
		stall:  s.t.streamWriteStall,
		done:   make(chan struct{}),
	}, nil
}

// confirm authenticates the entire hello, including ID, and both endpoint
// roles. The listener sends nothing encrypted before verifying the opener.
func (s *stream) confirm(hello []byte, opener bool) error {
	hash := sha256.Sum256(hello)
	role, peerRole := byte(roleDialer), byte(roleListener)
	if !opener {
		role, peerRole = peerRole, role
	}
	payload := append(hash[:], role)
	if opener {
		frame, err := s.sendCS.appendFrame(nil, frameConfirm, payload)
		if err != nil {
			return err
		}
		if err := writeStreamHandshake(s.conn, frame); err != nil {
			return err
		}
	}
	kind, p, err := readFrame(s.br, s.recvCS, maxConfirmFrame)
	if err != nil {
		return fmt.Errorf("stream key confirmation: %w", err)
	}
	if kind != frameConfirm || len(p) != sha256.Size+1 || !bytes.Equal(p[:sha256.Size], hash[:]) || p[sha256.Size] != peerRole {
		return errors.New("bad stream key-confirmation frame")
	}
	if !opener {
		var nonce [hsNonceLen]byte
		copy(nonce[:], hello[streamNonceOff:streamTagOff])
		s.owner.streamMu.Lock()
		s.owner.streamNonces[nonce] = true
		s.owner.streamMu.Unlock()
		frame, err := s.sendCS.appendFrame(nil, frameConfirm, payload)
		if err != nil {
			return err
		}
		return writeStreamHandshake(s.conn, frame)
	}
	return nil
}

// writeStreamHandshake retains the handshake's absolute deadline, including
// across short writes. Bulk writes use a separate progress deadline below.
func writeStreamHandshake(c net.Conn, b []byte) error {
	for len(b) > 0 {
		n, err := c.Write(b)
		b = b[n:]
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrNoProgress
		}
	}
	return nil
}

func (s *stream) ID() uint64 { return s.id }

func (s *stream) closed() bool {
	select {
	case <-s.done:
		return true
	case <-s.owner.done:
		return true
	default:
		return false
	}
}

func (s *stream) Close() error {
	var err error
	s.once.Do(func() {
		close(s.done)
		err = s.conn.Close()
		s.owner.removeStreamConn(s.conn)
	})
	return err
}

func (s *stream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if s.closed() {
		return 0, net.ErrClosed
	}
	if len(s.pending) > 0 {
		n := copy(p, s.pending)
		s.pending = s.pending[n:]
		return n, nil
	}
	if s.eof {
		return 0, io.EOF
	}
	var hdr [4]byte
	if _, err := io.ReadFull(s.br, hdr[:]); err != nil {
		return 0, s.readFailure(err)
	}
	n, err := frameLen(hdr, streamFrameLen)
	if err != nil {
		return 0, s.readFailure(err)
	}
	if cap(s.readBuf) < n {
		s.readBuf = make([]byte, n)
	}
	ct := s.readBuf[:n]
	if _, err := io.ReadFull(s.br, ct); err != nil {
		return 0, s.readFailure(err)
	}
	kind, payload, err := s.recvCS.open(hdr, ct)
	if err != nil {
		return 0, s.readFailure(err)
	}
	switch {
	case kind == streamFin && len(payload) == 0:
		s.eof = true
		return 0, io.EOF
	case kind == streamData && len(payload) > 0:
		n := copy(p, payload)
		s.pending = payload[n:]
		return n, nil
	default:
		return 0, s.readFailure(errors.New("invalid stream frame"))
	}
}

func (s *stream) readFailure(err error) error {
	_ = s.Close()
	// A bare TCP EOF is truncation. Only an authenticated fin is clean EOF.
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

func (s *stream) Write(p []byte) (int, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.closed() || s.writeClosed {
		return 0, net.ErrClosed
	}
	written := 0
	for len(p) > 0 {
		n := min(len(p), streamPayload)
		if err := s.writeFrame(streamData, p[:n]); err != nil {
			return written, err
		}
		written += n
		p = p[n:]
	}
	return written, nil
}

func (s *stream) CloseWrite() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.closed() {
		return net.ErrClosed
	}
	if s.writeClosed {
		return nil
	}
	if err := s.writeFrame(streamFin, nil); err != nil {
		return err
	}
	s.writeClosed = true
	return nil
}

func (s *stream) writeFrame(kind byte, payload []byte) error {
	var err error
	s.writeBuf, err = s.sendCS.appendFrame(s.writeBuf[:0], kind, payload)
	if err == nil {
		err = writeStreamProgress(s.conn, s.writeBuf, s.stall)
	}
	if err != nil {
		_ = s.Close() // A partial frame cannot safely be retried.
		return fmt.Errorf("netlink: stream write: %w", err)
	}
	return nil
}

func writeStreamProgress(c net.Conn, b []byte, stall time.Duration) error {
	for len(b) > 0 {
		if err := c.SetWriteDeadline(time.Now().Add(stall)); err != nil {
			return err
		}
		n, err := c.Write(b)
		b = b[n:]
		if err != nil {
			if n > 0 && isTimeout(err) {
				continue
			}
			return err
		}
		if n == 0 {
			return io.ErrNoProgress
		}
	}
	return nil
}
