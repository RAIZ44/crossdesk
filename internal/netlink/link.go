package netlink

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

// tuning holds timing knobs and test hooks. Production code always uses
// defaultTuning(); tests shorten the intervals and bind to loopback.
type tuning struct {
	listener    net.Listener                                    // if set, used instead of listening on listenAddr
	listenAddr  string                                          // "" = ":Port"
	udpAddr     string                                          // "" = ":Port+1"
	beaconDests func() []string                                 // nil = broadcast addresses
	dialContext func(context.Context, string) (net.Conn, error) // nil = TCP; in-memory test hook

	kdfIter          int
	pingInterval     time.Duration
	deadTimeout      time.Duration
	handshakeTimeout time.Duration // whole handshake
	helloTimeout     time.Duration // receiving the peer's clear-text hello
	writeStall       time.Duration // no write progress for this long = peer stalled
	streamWriteStall time.Duration // independent bulk sockets may stall longer than input
	dialTimeout      time.Duration
	beaconInterval   time.Duration
	backoffMin       time.Duration
	backoffMax       time.Duration
	stableAfter      time.Duration // a session that lived this long resets the backoff

	maxHandshakes      int // pending inbound handshakes in total
	maxHandshakesPerIP int // pending inbound handshakes per source address
}

func defaultTuning() tuning {
	return tuning{
		kdfIter:          kdfIterations,
		pingInterval:     500 * time.Millisecond,
		deadTimeout:      2 * time.Second,
		handshakeTimeout: 5 * time.Second,
		helloTimeout:     time.Second,
		writeStall:       2 * time.Second,
		streamWriteStall: 30 * time.Second,
		dialTimeout:      3 * time.Second,
		beaconInterval:   time.Second,
		backoffMin:       250 * time.Millisecond,
		backoffMax:       5 * time.Second,
		stableAfter:      10 * time.Second,

		maxHandshakes:      8,
		maxHandshakesPerIP: 2,
	}
}

const (
	maxNameLen       = 64
	logRepeatEvery   = 30 * time.Second
	discoveredMaxAge = 5 // beacon intervals after which a discovered address is stale
)

// Link owns the listener, discovery and dialing, and hands out at most one
// live authenticated Session at a time.
type Link struct {
	cfg       Config
	t         tuning
	logf      func(string, ...any)
	id        nodeID
	master    []byte
	beaconKey []byte
	peerAddr  string // normalized cfg.Peer ("" = none)

	ctx    context.Context
	cancel context.CancelFunc
	ln     net.Listener
	udp    net.PacketConn
	wg     sync.WaitGroup
	hsLim  *hsLimiter // inbound connections still handshaking

	mu             sync.Mutex
	closed         bool
	cur            *session
	pending        *session
	conns          map[net.Conn]struct{} // connections still handshaking
	discAddr       string
	discAt         time.Time
	logged         map[string]time.Time
	sessionChanged chan struct{} // broadcast when a handshake installs a new session

	notify    chan struct{} // cap 1: pending changed
	dialWake  chan struct{} // cap 1: discovery found a dial target
	sessions  chan Session
	done      chan struct{}
	closeOnce sync.Once
}

// Start validates cfg, derives the master key (deliberately slow, done once),
// starts listening on TCP cfg.Port and, if enabled, UDP discovery on
// cfg.Port+1, and begins dialing cfg.Peer or discovered peers. Canceling ctx
// is equivalent to calling Close.
func Start(ctx context.Context, cfg Config) (*Link, error) {
	return start(ctx, cfg, defaultTuning())
}

func start(ctx context.Context, cfg Config, t tuning) (*Link, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg, peerAddr, err := normalizeConfig(cfg)
	if err != nil {
		return nil, err
	}
	l := &Link{
		cfg:            cfg,
		t:              t,
		peerAddr:       peerAddr,
		hsLim:          newHSLimiter(t.maxHandshakes, t.maxHandshakesPerIP),
		conns:          make(map[net.Conn]struct{}),
		logged:         make(map[string]time.Time),
		sessionChanged: make(chan struct{}),
		notify:         make(chan struct{}, 1),
		dialWake:       make(chan struct{}, 1),
		sessions:       make(chan Session),
		done:           make(chan struct{}),
	}
	userLog := cfg.Logf
	if userLog == nil {
		userLog = func(string, ...any) {}
	}
	l.logf = func(format string, args ...any) { userLog("netlink: "+format, args...) }

	if _, err := rand.Read(l.id[:]); err != nil {
		return nil, fmt.Errorf("netlink: node id: %w", err)
	}
	if l.master, err = deriveMaster(cfg.Passphrase, t.kdfIter); err != nil {
		return nil, fmt.Errorf("netlink: key derivation: %w", err)
	}
	if l.beaconKey, err = deriveBeaconKey(l.master); err != nil {
		return nil, fmt.Errorf("netlink: key derivation: %w", err)
	}

	l.ctx, l.cancel = context.WithCancel(context.Background())
	if t.listener != nil {
		l.ln = t.listener
	} else {
		addr := t.listenAddr
		if addr == "" {
			addr = ":" + strconv.Itoa(cfg.Port)
		}
		lc := net.ListenConfig{KeepAlive: keepAlive}
		if l.ln, err = lc.Listen(l.ctx, "tcp", addr); err != nil {
			l.cancel()
			return nil, fmt.Errorf("netlink: listen: %w", err)
		}
	}
	if cfg.Discovery {
		addr := t.udpAddr
		if addr == "" {
			addr = ":" + strconv.Itoa(cfg.Port+1)
		}
		if l.udp, err = listenUDP(l.ctx, addr); err != nil {
			_ = l.ln.Close()
			l.cancel()
			return nil, fmt.Errorf("netlink: discovery listen: %w", err)
		}
	}

	l.wg.Add(2)
	go l.acceptLoop()
	go l.deliverLoop()
	if cfg.Discovery {
		l.wg.Add(2)
		go l.beaconSendLoop()
		go l.beaconRecvLoop()
	}
	if peerAddr != "" || cfg.Discovery {
		l.wg.Add(1)
		go l.dialLoop()
	}
	go func() {
		select {
		case <-ctx.Done():
			_ = l.Close()
		case <-l.done:
		}
	}()

	mode := "listen only"
	switch {
	case peerAddr != "" && cfg.Discovery:
		mode = "dialing " + peerAddr + ", discovery on"
	case peerAddr != "":
		mode = "dialing " + peerAddr
	case cfg.Discovery:
		mode = "discovery on"
	}
	l.logf("%q listening on %s (node %x, %s)", cfg.Name, l.ln.Addr(), l.id[:4], mode)
	return l, nil
}

func listenUDP(ctx context.Context, addr string) (net.PacketConn, error) {
	lc := net.ListenConfig{
		Control: func(network, address string, c syscall.RawConn) error {
			var serr error
			if err := c.Control(func(fd uintptr) { serr = setBroadcast(fd) }); err != nil {
				return err
			}
			return serr
		},
	}
	return lc.ListenPacket(ctx, "udp4", addr)
}

// normalizeConfig validates cfg, fills defaults and returns the dial address
// for cfg.Peer ("" if unset).
func normalizeConfig(cfg Config) (Config, string, error) {
	if utf8.RuneCountInString(cfg.Passphrase) < 8 {
		return cfg, "", errors.New("netlink: passphrase must be at least 8 characters")
	}
	if k, ok := canonicalKey(cfg.Passphrase); ok {
		cfg.Passphrase = k // generated pairing key: tolerate case/separator typos
	}
	if cfg.Port == 0 {
		cfg.Port = DefaultPort
	}
	if cfg.Port < 1 || cfg.Port > 65534 { // Port+1 must be a valid UDP port
		return cfg, "", fmt.Errorf("netlink: port %d out of range 1-65534", cfg.Port)
	}
	if cfg.Name == "" {
		if h, err := os.Hostname(); err == nil {
			cfg.Name = h
		}
	}
	cfg.Name = truncateName(sanitizeName(cfg.Name))
	var peer string
	if p := strings.TrimSpace(cfg.Peer); p != "" {
		host, port, err := net.SplitHostPort(p)
		if err != nil {
			// No port given: "host", "1.2.3.4", "fe80::1" or "[fe80::1]".
			host = strings.TrimSuffix(strings.TrimPrefix(p, "["), "]")
			port = strconv.Itoa(cfg.Port)
		}
		pn, perr := strconv.Atoi(port)
		if host == "" || strings.ContainsAny(host, " /") || perr != nil || pn < 1 || pn > 65535 {
			return cfg, "", fmt.Errorf("netlink: invalid peer address %q (want host or host:port)", cfg.Peer)
		}
		peer = net.JoinHostPort(host, strconv.Itoa(pn))
	}
	return cfg, peer, nil
}

// sanitizeName strips control and other non-printable characters so a peer
// cannot inject terminal escapes into our logs.
func sanitizeName(s string) string {
	return strings.Map(func(r rune) rune {
		if r == utf8.RuneError || !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, s)
}

// truncateName cuts s to maxNameLen bytes on a rune boundary.
func truncateName(s string) string {
	if len(s) <= maxNameLen {
		return s
	}
	cut := maxNameLen
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// Sessions delivers each newly authenticated session. At most one session is
// live at a time: a new one is only delivered after the previous one has
// ended (or was superseded and closed). The channel is never closed; use
// Done or the Start context to learn that the Link has shut down.
func (l *Link) Sessions() <-chan Session { return l.sessions }

// Done is closed once Close has finished.
func (l *Link) Done() <-chan struct{} { return l.done }

// Close stops listening, discovery and dialing, closes the live session and
// waits for every goroutine to exit. It is safe to call more than once.
func (l *Link) Close() error {
	l.closeOnce.Do(func() {
		l.mu.Lock()
		l.closed = true
		cur := l.cur
		conns := make([]net.Conn, 0, len(l.conns))
		for c := range l.conns {
			conns = append(conns, c)
		}
		l.mu.Unlock()

		l.cancel()
		_ = l.ln.Close()
		if l.udp != nil {
			_ = l.udp.Close()
		}
		for _, c := range conns {
			_ = c.Close()
		}
		if cur != nil {
			cur.closeWith(nil, true)
		}
		l.wg.Wait()
		close(l.done)
	})
	return nil
}

// tcpPort is the port we actually listen on (it differs from cfg.Port only
// in tests that listen on port 0).
func (l *Link) tcpPort() int {
	if ta, ok := l.ln.Addr().(*net.TCPAddr); ok {
		return ta.Port
	}
	return l.cfg.Port
}

// logLimited logs at most once per logRepeatEvery for a given key, so a peer
// that is down (or a wrong passphrase) doesn't flood the log every backoff.
func (l *Link) logLimited(key, format string, args ...any) {
	now := time.Now()
	l.mu.Lock()
	last, ok := l.logged[key]
	if ok && now.Sub(last) < logRepeatEvery {
		l.mu.Unlock()
		return
	}
	if len(l.logged) > 256 {
		clear(l.logged)
	}
	l.logged[key] = now
	l.mu.Unlock()
	l.logf(format, args...)
}

func (l *Link) sleep(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-l.ctx.Done():
		return false
	}
}

// current returns the live session, if any.
func (l *Link) current() *session {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cur != nil && !l.cur.isDone() {
		return l.cur
	}
	return nil
}

func (l *Link) trackConn(c net.Conn) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return false
	}
	l.conns[c] = struct{}{}
	return true
}

func (l *Link) untrackConn(c net.Conn) {
	l.mu.Lock()
	delete(l.conns, c)
	l.mu.Unlock()
}

// handshakeConn authenticates c and returns an unstarted session. onHello
// (may be nil) runs once the peer's hello has arrived.
func (l *Link) handshakeConn(c net.Conn, dialer bool, onHello func(), local *sessionHello) (*session, error) {
	if !l.trackConn(c) {
		_ = c.Close()
		return nil, ErrClosed
	}
	defer l.untrackConn(c)
	tuneTCP(c)
	br := bufio.NewReaderSize(c, readBufSize)
	return l.handshakeSession(c, br, dialer, onHello, time.Now(), local)
}

func (l *Link) handshakeSession(c net.Conn, br *bufio.Reader, dialer bool, onHello func(), started time.Time, local *sessionHello) (*session, error) {
	res, err := handshake(c, br, dialer, hsConfig{
		master:       l.master,
		id:           l.id,
		name:         l.cfg.Name,
		port:         uint16(l.tcpPort()),
		timeout:      l.t.handshakeTimeout,
		helloTimeout: l.t.helloTimeout,
		onHello:      onHello,
		started:      started,
		local:        local,
	})
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	return newSession(c, br, res, &l.t, l.logf), nil
}

// logHandshakeErr reports a failed handshake. host is used as the rate-limit
// key since an accepting side sees a new source port every attempt.
func (l *Link) logHandshakeErr(addr string, err error) {
	if l.ctx.Err() != nil {
		return
	}
	host, _, herr := net.SplitHostPort(addr)
	if herr != nil {
		host = addr
	}
	switch {
	case errors.Is(err, errPassphrase):
		l.logLimited("pass:"+host, "passphrase mismatch with %s: both machines must use the same passphrase", addr)
	case errors.Is(err, errSelf):
		l.logLimited("self:"+host, "%s is this node itself; ignoring", addr)
	case errors.Is(err, errNotPeer):
		l.logLimited("notpeer:"+host, "connection from %s: %v", addr, err)
	case errors.Is(err, errVersion):
		l.logLimited("version:"+host, "handshake with %s failed: %v (update both machines)", addr, err)
	default:
		l.logLimited("hs:"+host, "handshake with %s failed: %v", addr, err)
	}
}

func (l *Link) acceptLoop() {
	defer l.wg.Done()
	for {
		c, err := l.ln.Accept()
		if err != nil {
			if l.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			// e.g. EMFILE: back off instead of spinning.
			l.logLimited("accept", "accept: %v", err)
			if !l.sleep(100 * time.Millisecond) {
				return
			}
			continue
		}
		l.mu.Lock()
		if l.closed {
			l.mu.Unlock()
			_ = c.Close()
			return
		}
		l.wg.Add(1)
		l.mu.Unlock()
		addr := c.RemoteAddr().String()
		host, _, herr := net.SplitHostPort(addr)
		if herr != nil {
			host = addr
		}
		e, victims := l.hsLim.admit(c, host)
		for _, v := range victims {
			if err := closeEvictedHandshake(v.conn); err != nil {
				l.logLimited("hsevictclose", "closing evicted handshake from %s: %v", v.conn.RemoteAddr(), err)
			}
			l.logLimited("hsevict", "too many unauthenticated connections pending; dropped the oldest (from %s)", v.conn.RemoteAddr())
		}
		go func() {
			defer l.wg.Done()
			s, st, err := l.acceptHandshake(c, func() { l.hsLim.helloDone(e) })
			if !l.hsLim.release(e) {
				// Evicted, possibly in the instant after it authenticated:
				// its connection is closed, so never register it.
				if s != nil {
					s.closeWith(nil, true)
				}
				if st != nil {
					_ = st.Close()
				}
				return
			}
			if err != nil {
				l.logHandshakeErr(addr, err)
				return
			}
			if st != nil {
				select {
				case st.owner.streams <- st:
				case <-st.owner.done:
					_ = st.Close()
				case <-l.ctx.Done():
					_ = st.Close()
				}
				return
			}
			l.register(s)
		}()
	}
}

func closeEvictedHandshake(c net.Conn) error {
	var lingerErr error
	if tcp, ok := c.(*net.TCPConn); ok {
		// No authenticated data belongs to an evicted handshake. Reset TCP
		// instead of leaving a graceful close in FIN_WAIT/TIME_WAIT: rapid
		// silent reconnects can otherwise exhaust the host's socket buffers
		// despite the limiter bounding the number of live handshakes.
		lingerErr = tcp.SetLinger(0)
	}
	return errors.Join(lingerErr, c.Close())
}

// register applies the duplicate-connection rule and, if s is kept, starts it
// and queues it for delivery. It reports whether s was kept.
//
// Rule (both ends evaluate it identically because both know both NodeIDs):
// between two live sessions to the same peer, keep the one whose dialer has
// the smaller NodeID. If both were dialed by the same node, the newer one
// wins: a node only redials once it considers its previous session dead, so
// the older one is a zombie the other end has not noticed yet. A live session
// to a different node is never displaced.
func (l *Link) register(s *session) bool {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		s.closeWith(nil, true)
		return false
	}
	old := l.cur
	if old != nil && !old.isDone() {
		keepOld := true
		if old.peerID == s.peerID {
			keepOld = bytes.Compare(old.dialerID[:], s.dialerID[:]) < 0
		}
		if keepOld {
			l.mu.Unlock()
			if old.peerID == s.peerID {
				l.logf("duplicate connection from %s: keeping the existing session", s.remote)
			} else {
				l.logf("rejecting connection from node %x at %s: already connected to %s", s.peerID[:4], s.remote, old.label())
			}
			s.closeWith(nil, true)
			return false
		}
	}
	l.cur = s
	l.pending = s
	if l.sessionChanged != nil {
		close(l.sessionChanged)
	}
	l.sessionChanged = make(chan struct{})
	s.start(&l.wg)
	l.mu.Unlock()
	if old != nil && !old.isDone() {
		l.logf("duplicate connection: replacing session %s with %s", old.remote, s.remote)
		old.closeWith(nil, true)
	}
	l.logf("connected to %s", s.label())
	select {
	case l.notify <- struct{}{}:
	default:
	}
	return true
}

func (l *Link) takePending() *session {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.pending
	l.pending = nil
	return s
}

// deliverLoop hands registered sessions to the consumer without ever holding
// l.mu while blocked, and drops sessions that died before being taken.
func (l *Link) deliverLoop() {
	defer l.wg.Done()
	var s *session
	for {
		if s == nil {
			if s = l.takePending(); s == nil {
				select {
				case <-l.notify:
					continue
				case <-l.ctx.Done():
					return
				}
			}
		}
		if s.isDone() {
			s = nil
			continue
		}
		select {
		case l.sessions <- s:
			s = nil
		case <-s.done:
			s = nil
		case <-l.notify:
			if n := l.takePending(); n != nil {
				s = n
			}
		case <-l.ctx.Done():
			return
		}
	}
}

func (l *Link) setDiscovered(addr string) {
	l.mu.Lock()
	changed := l.discAddr != addr
	l.discAddr = addr
	l.discAt = time.Now()
	l.mu.Unlock()
	if changed || l.current() == nil {
		select {
		case l.dialWake <- struct{}{}:
		default:
		}
	}
}

func (l *Link) dialTarget() string {
	if l.peerAddr != "" {
		return l.peerAddr
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.discAddr != "" && time.Since(l.discAt) < discoveredMaxAge*l.t.beaconInterval {
		return l.discAddr
	}
	return ""
}

// dialLoop keeps exactly one outgoing dial attempt going whenever there is a
// target and no live session, backing off exponentially between failures.
func (l *Link) dialLoop() {
	defer l.wg.Done()
	backoff := l.t.backoffMin
	grow := func() { backoff = min(backoff*2, l.t.backoffMax) }
	for l.ctx.Err() == nil {
		if s := l.current(); s != nil {
			// Live session (dialed by either side): wait for it to end, then
			// redial promptly.
			select {
			case <-s.done:
			case <-l.ctx.Done():
				return
			}
			if time.Since(s.started) >= l.t.stableAfter {
				backoff = l.t.backoffMin
			}
			if !l.sleep(backoff) {
				return
			}
			grow()
			continue
		}
		addr := l.dialTarget()
		if addr == "" {
			select {
			case <-l.dialWake:
			case <-l.ctx.Done():
				return
			}
			continue
		}
		local, err := newSessionHello(l.id, uint16(l.tcpPort()))
		if err != nil {
			l.logLimited("hello", "cannot prepare handshake: %v", err)
		} else {
			c, err := l.t.dial(l.ctx, addr)
			if err != nil {
				if l.ctx.Err() == nil {
					l.logLimited("dial:"+addr, "cannot reach %s: %v (retrying)", addr, err)
				}
			} else if s, err := l.handshakeConn(c, true, nil, local); err != nil {
				l.logHandshakeErr(addr, err)
			} else if l.register(s) {
				continue // the top of the loop waits for it
			}
		}
		if !l.sleep(backoff) {
			return
		}
		grow()
	}
}

func (t *tuning) dial(ctx context.Context, addr string) (net.Conn, error) {
	if t.dialContext != nil {
		return t.dialContext(ctx, addr)
	}
	d := net.Dialer{Timeout: t.dialTimeout, KeepAlive: keepAlive}
	return d.DialContext(ctx, "tcp", addr)
}
