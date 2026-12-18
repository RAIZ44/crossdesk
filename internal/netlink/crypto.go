package netlink

import (
	"bufio"
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"time"
)

// Security model and its limits
//
// The handshake mixes three inputs into the session keys: the
// passphrase-derived master key, a fresh ephemeral X25519 exchange, and the
// full clear-text transcript (both hellos, in dialer/listener order). The
// ephemeral exchange gives forward secrecy: an observer who records traffic
// and later learns the passphrase still cannot decrypt those sessions,
// because the X25519 private keys only ever lived in memory for the
// duration of the handshake. It does not protect a session against an
// attacker who already knows the passphrase while it is set up (they can
// then run an active man-in-the-middle).
//
// What this design cannot remove is an OFFLINE passphrase-guessing oracle.
// Discovery beacons carry an HMAC keyed by the passphrase, and a dialer's
// key-confirmation frame is sealed under keys derived from it, so anyone on
// the LAN who captures one of them (or gets dialed) can test guesses at
// PBKDF2 cost without talking to us again. Only a PAKE (e.g. CPace or
// SPAKE2, neither of which is in the Go standard library) closes that
// oracle. The listener at least confirms only after verifying the dialer, so
// merely connecting to a node does not hand out an oracle for free. The
// practical defence is entropy: GenerateKey produces a 140-bit pairing key
// that no offline search can reach, and PassphraseStrengthWarning flags
// short human-chosen passphrases.

// Wire constants. Everything multi-byte on the wire is big-endian (network
// order); proto payloads carry their own little-endian encoding inside.
const (
	// protoVersion is carried in handshake hellos and beacons. v2 added the
	// ephemeral X25519 key to the hello and chunked bulk transfers.
	// v3 adds the listen port and session-bound streams. The
	// magic stayed the same on purpose: a v1 build reads our magic, then our
	// version byte, and reports a clean version mismatch (and so do we).
	protoVersion = 3

	nodeIDLen  = 16
	hsNonceLen = 32
	ecdhPubLen = 32 // X25519 public key
	// helloLen is the size of the clear-text handshake hello:
	// magic(4) | version(1) | NodeID(16) | nonce(32) | listen port(2) |
	// X25519 public key(32).
	helloLen      = 4 + 1 + nodeIDLen + hsNonceLen + 2 + ecdhPubLen
	helloNonceOff = 5 + nodeIDLen
	helloPortOff  = helloNonceOff + hsNonceLen
	helloPubOff   = helloPortOff + 2

	tagLen = 16 // AES-GCM tag
	// maxFrameLen bounds the u32 length prefix (= ciphertext incl. tag). It is
	// checked before any allocation so a hostile length cannot exhaust memory.
	maxFrameLen = 8 << 20
	minFrameLen = 1 + tagLen // kind byte + tag
	maxPayload  = maxFrameLen - minFrameLen

	// maxConfirmFrame bounds the key-confirmation frame during the handshake,
	// where we must not allocate megabytes for an unauthenticated peer.
	maxConfirmFrame = 512

	kdfSalt       = "crossdesk-v1"
	kdfIterations = 210000
)

// Frame kinds. The kind byte is the first byte of the GCM plaintext, so it
// is authenticated along with the payload; the length prefix is
// authenticated as GCM additional data.
const (
	frameApp     = 0 // proto payload (high priority)
	framePing    = 1
	framePong    = 2
	frameConfirm = 3 // key confirmation, first frame each way
	frameChunk   = 4 // one piece of a bulk (clipboard) message, see conn.go
	frameAck     = 5 // u32 count of chunk frames received so far
)

var (
	helloMagic   = [4]byte{'M', 'S', 'H', 'K'}
	confirmMagic = [8]byte{'M', 'S', 'H', 'R', '-', 'K', 'C', '3'}
)

type nodeID [nodeIDLen]byte

var (
	errNotPeer      = errors.New("not a Crossdesk peer (bad handshake magic)")
	errVersion      = errors.New("protocol version mismatch")
	errSelf         = errors.New("connected to ourselves")
	errPassphrase   = errors.New("passphrase mismatch")
	errAuth         = errors.New("frame authentication failed")
	errFrameSize    = errors.New("invalid frame length")
	errTooLarge     = errors.New("netlink: message too large")
	errNonceExhaust = errors.New("nonce counter exhausted")
)

// deriveMaster stretches the passphrase once per process. The salt is a fixed
// protocol constant (both peers must derive the same key without a prior
// exchange); per-session freshness comes from the handshake's ephemeral
// X25519 keys and nonces.
func deriveMaster(passphrase string, iter int) ([]byte, error) {
	return pbkdf2.Key(sha256.New, passphrase, []byte(kdfSalt), iter, 32)
}

// deriveBeaconKey derives the discovery HMAC key, domain-separated from the
// session keys so a beacon tag can never be confused with session material.
func deriveBeaconKey(master []byte) ([]byte, error) {
	return hkdf.Key(sha256.New, master, nil, "crossdesk-v1 beacon hmac", 32)
}

// cipherState is one direction of an encrypted stream. The GCM nonce is a
// 96-bit counter (hi:32 | lo:64, big-endian) that is never transmitted: TCP
// delivers frames in order, so both ends advance their counters in lockstep
// and any replayed, dropped or reordered frame fails authentication.
type cipherState struct {
	aead      cipher.AEAD
	hi        uint32
	lo        uint64
	exhausted bool
	nonce     [12]byte
}

func newCipherState(key []byte) (*cipherState, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &cipherState{aead: aead}, nil
}

// next returns the nonce for the next frame and advances the counter. Once
// all 2^96 values are used the state refuses to produce more (the session is
// then closed), so a nonce is never reused under the same key.
func (c *cipherState) next() ([]byte, error) {
	if c.exhausted {
		return nil, errNonceExhaust
	}
	binary.BigEndian.PutUint32(c.nonce[0:4], c.hi)
	binary.BigEndian.PutUint64(c.nonce[4:12], c.lo)
	c.lo++
	if c.lo == 0 {
		c.hi++
		if c.hi == 0 {
			c.exhausted = true
		}
	}
	return c.nonce[:], nil
}

// appendFrame appends one complete wire frame (u32 length | ciphertext) to
// dst and returns the extended slice. Sealing happens in place, so the only
// copy is the payload into dst.
func (c *cipherState) appendFrame(dst []byte, kind byte, payload []byte) ([]byte, error) {
	if len(payload) > maxPayload {
		return dst, errTooLarge
	}
	nonce, err := c.next()
	if err != nil {
		return dst, err
	}
	ctLen := 1 + len(payload) + tagLen
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(ctLen))
	dst = slices.Grow(dst, 4+ctLen)
	dst = append(dst, hdr[:]...)
	start := len(dst)
	dst = append(dst, kind)
	dst = append(dst, payload...)
	// Capacity was reserved above, so Seal writes the ciphertext and tag over
	// the plaintext without reallocating.
	out := c.aead.Seal(dst[start:start], nonce, dst[start:], hdr[:])
	return dst[:start+len(out)], nil
}

// open authenticates and decrypts ct (which is overwritten) using the length
// prefix hdr as additional data.
func (c *cipherState) open(hdr [4]byte, ct []byte) (kind byte, payload []byte, err error) {
	nonce, err := c.next()
	if err != nil {
		return 0, nil, err
	}
	pt, err := c.aead.Open(ct[:0], nonce, ct, hdr[:])
	if err != nil || len(pt) < 1 {
		return 0, nil, errAuth
	}
	return pt[0], pt[1:], nil
}

// frameLen validates a length prefix.
func frameLen(hdr [4]byte, limit int) (int, error) {
	n := binary.BigEndian.Uint32(hdr[:])
	if n < minFrameLen || uint64(n) > uint64(limit) {
		return 0, fmt.Errorf("%w %d", errFrameSize, n)
	}
	return int(n), nil
}

// readFrame reads and opens one frame of at most limit ciphertext bytes.
// The session reader has its own loop that also refreshes read deadlines;
// this is for tests and other simple readers.
func readFrame(r io.Reader, cs *cipherState, limit int) (byte, []byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n, err := frameLen(hdr, limit)
	if err != nil {
		return 0, nil, err
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return 0, nil, err
	}
	return cs.open(hdr, buf)
}

type hsConfig struct {
	master []byte
	id     nodeID
	name   string
	port   uint16 // local listen port; zero uses DefaultPort for standalone handshakes
	// timeout bounds the whole handshake; helloTimeout (if shorter) bounds
	// the wait for the peer's clear-text hello, so a silent connection is
	// dropped quickly.
	timeout      time.Duration
	helloTimeout time.Duration
	// onHello, if set, is called once the peer's hello has been read and
	// validated (the accept side uses it to prefer evicting silent
	// connections).
	onHello func()
	started time.Time     // accept time, when dispatch has already read part of the hello
	local   *sessionHello // dialers prepare this before connecting
}

type sessionHello struct {
	wire [helloLen]byte
	eph  *ecdh.PrivateKey
}

// newSessionHello prepares all expensive work before an outbound TCP dial.
// Otherwise a fast silent-connection flood can evict the new socket while
// its dialer is still computing X25519 and has not sent even the magic.
// Each dial attempt needs a fresh hello, including attempts that fail.
func newSessionHello(id nodeID, port uint16) (*sessionHello, error) {
	eph, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	h := &sessionHello{eph: eph}
	copy(h.wire[:4], helloMagic[:])
	h.wire[4] = protoVersion
	copy(h.wire[5:helloNonceOff], id[:])
	if _, err := rand.Read(h.wire[helloNonceOff:helloPortOff]); err != nil {
		return nil, err
	}
	if port == 0 {
		port = DefaultPort
	}
	binary.BigEndian.PutUint16(h.wire[helloPortOff:helloPubOff], port)
	copy(h.wire[helloPubOff:], eph.PublicKey().Bytes())
	return h, nil
}

type hsResult struct {
	peerID         nodeID
	dialerID       nodeID
	peerName       string
	send           *cipherState
	recv           *cipherState
	peerPort       uint16
	streamSecret   [32]byte
	transcriptHash [sha256.Size]byte
}

const (
	roleDialer   = 0
	roleListener = 1
)

// rejectMarker is what a listener sends instead of its confirm frame when
// the dialer's confirm did not authenticate: a zero length prefix, which is
// never a valid frame. It is unauthenticated (anyone could forge it) and only
// turns a bare EOF into a clear "passphrase mismatch" on the dialer.
var rejectMarker = [4]byte{}

// handshake authenticates a fresh TCP connection and derives the session
// keys. The peer's hello must arrive within helloTimeout and the whole
// exchange must finish within timeout, so a peer that connects and goes
// silent cannot pin this goroutine.
//
//  1. Both sides send hello = magic | version | NodeID | 32 random bytes |
//     listen port | ephemeral X25519 public key.
//  2. shared = X25519(my ephemeral private, peer ephemeral public);
//     keys = HKDF-SHA256(ikm = master || shared,
//     salt = label | 'D' | dialerHello | 'L' | listenerHello)
//     split into a dialer->listener and a listener->dialer AES-256-GCM key.
//     The transcript binds the keys to both NodeIDs, nonces, ephemeral keys
//     and the roles; the ECDH secret gives forward secrecy.
//  3. The dialer sends an encrypted confirm frame (magic | role | name). The
//     listener verifies it and only then answers with its own confirm, or
//     with rejectMarker if it did not authenticate (passphrases differ).
func handshake(conn net.Conn, br *bufio.Reader, dialer bool, hc hsConfig) (*hsResult, error) {
	start := time.Now()
	if !hc.started.IsZero() {
		start = hc.started
	}
	helloTO := hc.helloTimeout
	if helloTO <= 0 || helloTO > hc.timeout {
		helloTO = hc.timeout
	}
	if err := conn.SetDeadline(start.Add(helloTO)); err != nil {
		return nil, err
	}
	var mine, theirs [helloLen]byte
	res := &hsResult{}
	var peerPub *ecdh.PublicKey
	var helloErr error
	if !dialer {
		// Stream dispatch has already read from this socket. Consume and mark
		// a session hello before generating or writing our reply, otherwise
		// the limiter can evict this active peer as a silent connection while
		// cheaper, truly silent stream-dispatch sockets churn through it.
		theirs, peerPub, helloErr = readSessionHello(br, hc, res)
		if helloErr != nil && !errors.Is(helloErr, errVersion) {
			return nil, helloErr
		}
		// Still send our version to an old peer so both ends can diagnose
		// the mismatch, even if that peer's hello has a different length.
	}
	local := hc.local
	if local == nil {
		var err error
		local, err = newSessionHello(hc.id, hc.port)
		if err != nil {
			return nil, err
		}
	}
	mine = local.wire
	if _, err := conn.Write(mine[:]); err != nil {
		return nil, err
	}
	if dialer {
		theirs, peerPub, helloErr = readSessionHello(br, hc, res)
	}
	if helloErr != nil {
		return nil, helloErr
	}
	if err := conn.SetDeadline(start.Add(hc.timeout)); err != nil {
		return nil, err
	}
	// ECDH rejects low-order points (an all-zero shared secret).
	shared, err := local.eph.ECDH(peerPub)
	if err != nil {
		return nil, errors.New("bad ephemeral key in hello")
	}

	dHello, lHello := mine[:], theirs[:]
	myRole, peerRole := byte(roleDialer), byte(roleListener)
	res.dialerID = hc.id
	if !dialer {
		dHello, lHello = lHello, dHello
		myRole, peerRole = peerRole, myRole
		res.dialerID = res.peerID
	}
	res.send, res.recv, res.streamSecret, res.transcriptHash, err = sessionSecrets(hc.master, shared, dHello, lHello, dialer)
	clear(shared)
	if err != nil {
		return nil, err
	}

	name := truncateName(hc.name)
	payload := make([]byte, 0, len(confirmMagic)+2+len(name))
	payload = append(payload, confirmMagic[:]...)
	payload = append(payload, myRole, byte(len(name)))
	payload = append(payload, name...)
	frame, err := res.send.appendFrame(nil, frameConfirm, payload)
	if err != nil {
		return nil, err
	}

	if dialer {
		if _, err := conn.Write(frame); err != nil {
			return nil, err
		}
	}
	kind, pl, err := readConfirm(br, res.recv)
	if err != nil {
		if !dialer && errors.Is(err, errPassphrase) {
			_, _ = conn.Write(rejectMarker[:]) // best effort, see rejectMarker
		}
		return nil, err
	}
	// The frame authenticated, so the peer holds the same key. The checks
	// below reject a reflected copy of our own confirm (wrong role) and
	// malformed content.
	if kind != frameConfirm || len(pl) < len(confirmMagic)+2 ||
		subtle.ConstantTimeCompare(pl[:len(confirmMagic)], confirmMagic[:]) != 1 ||
		pl[len(confirmMagic)] != peerRole {
		return nil, errors.New("bad key-confirmation frame")
	}
	nl := int(pl[len(confirmMagic)+1])
	rest := pl[len(confirmMagic)+2:]
	if nl > len(rest) {
		return nil, errors.New("bad key-confirmation frame")
	}
	res.peerName = sanitizeName(string(rest[:nl]))
	if !dialer {
		if _, err := conn.Write(frame); err != nil {
			return nil, err
		}
	}

	if err := conn.SetDeadline(time.Time{}); err != nil {
		return nil, err
	}
	return res, nil
}

func readSessionHello(r io.Reader, hc hsConfig, res *hsResult) (hello [helloLen]byte, pub *ecdh.PublicKey, err error) {
	// Magic and version first, so a peer speaking another version (whose
	// hello may be shorter) is reported as such instead of as an EOF.
	if _, err = io.ReadFull(r, hello[:5]); err != nil {
		return hello, nil, err
	}
	if !bytes.Equal(hello[:4], helloMagic[:]) {
		return hello, nil, errNotPeer
	}
	if hello[4] != protoVersion {
		return hello, nil, fmt.Errorf("%w: peer speaks v%d, we speak v%d", errVersion, hello[4], protoVersion)
	}
	if _, err = io.ReadFull(r, hello[5:]); err != nil {
		return hello, nil, err
	}
	res.peerPort = binary.BigEndian.Uint16(hello[helloPortOff:helloPubOff])
	if res.peerPort == 0 {
		return hello, nil, errors.New("invalid listen port in hello")
	}
	copy(res.peerID[:], hello[5:helloNonceOff])
	if res.peerID == hc.id {
		return hello, nil, errSelf
	}
	pub, err = ecdh.X25519().NewPublicKey(hello[helloPubOff:])
	if err != nil {
		return hello, nil, errors.New("bad ephemeral key in hello")
	}
	if hc.onHello != nil {
		hc.onHello()
	}
	return hello, pub, nil
}

// sessionKeys runs the key schedule described at handshake and returns this
// side's send and receive cipher states.
func sessionKeys(master, shared, dHello, lHello []byte, dialer bool) (send, recv *cipherState, err error) {
	send, recv, _, _, err = sessionSecrets(master, shared, dHello, lHello, dialer)
	return send, recv, err
}

// sessionSecrets also retains independent key material for bulk streams. It
// never exposes the input session's traffic keys to stream handshakes.
func sessionSecrets(master, shared, dHello, lHello []byte, dialer bool) (send, recv *cipherState, secret [32]byte, transcriptHash [sha256.Size]byte, err error) {
	ikm := make([]byte, 0, len(master)+len(shared))
	ikm = append(ikm, master...)
	ikm = append(ikm, shared...)
	defer clear(ikm)
	const label = "crossdesk-v3 handshake transcript"
	transcript := make([]byte, 0, len(label)+2+len(dHello)+len(lHello))
	transcript = append(transcript, label...)
	transcript = append(transcript, 'D')
	transcript = append(transcript, dHello...)
	transcript = append(transcript, 'L')
	transcript = append(transcript, lHello...)
	transcriptHash = sha256.Sum256(transcript)
	keys, err := hkdf.Key(sha256.New, ikm, transcript, "crossdesk-v3 session keys: dialer->listener | listener->dialer | streams", 96)
	if err != nil {
		return nil, nil, secret, transcriptHash, err
	}
	defer clear(keys) // the AES key schedules live inside the cipher objects
	copy(secret[:], keys[64:])
	sendKey, recvKey := keys[:32], keys[32:64]
	if !dialer {
		sendKey, recvKey = recvKey, sendKey
	}
	if send, err = newCipherState(sendKey); err != nil {
		return nil, nil, secret, transcriptHash, err
	}
	if recv, err = newCipherState(recvKey); err != nil {
		return nil, nil, secret, transcriptHash, err
	}
	return send, recv, secret, transcriptHash, nil
}

// readConfirm reads the peer's key-confirmation frame. A frame that fails to
// authenticate, or the listener's rejectMarker, means the passphrases differ.
func readConfirm(r io.Reader, cs *cipherState) (byte, []byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	if hdr == rejectMarker {
		return 0, nil, fmt.Errorf("%w (rejected by peer)", errPassphrase)
	}
	n, err := frameLen(hdr, maxConfirmFrame)
	if err != nil {
		return 0, nil, err
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return 0, nil, err
	}
	kind, pl, err := cs.open(hdr, buf)
	if errors.Is(err, errAuth) {
		return 0, nil, errPassphrase
	}
	return kind, pl, err
}
