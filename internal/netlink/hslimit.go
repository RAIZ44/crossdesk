package netlink

import (
	"net"
	"sync"
)

// hsLimiter bounds the inbound connections that are still handshaking
// (unauthenticated) so an attacker on the LAN cannot exhaust memory or
// goroutines, without letting the attacker lock the real peer out:
//
//   - at most perIP pending handshakes per source address, and at most max
//     in total;
//   - when either limit is hit, the OLDEST pending handshake in that scope is
//     evicted (its connection closed) to make room, instead of refusing the
//     newcomer. Connections that have not even sent their hello yet are
//     evicted before ones that have.
//
// A legitimate peer sends its hello immediately and completes the handshake
// within a couple of round trips, so it always gets in unless the attacker
// opens more than max connections per round trip. Authenticated sessions are
// never in the limiter, so a flood cannot tear down a live session.
type hsLimiter struct {
	mu      sync.Mutex
	max     int
	perIP   int
	pending []*hsEntry // admission order, oldest first
}

type hsEntry struct {
	conn    net.Conn
	key     string // source host
	helloed bool   // the peer's hello has arrived
	evicted bool
	gone    bool // released or evicted
}

func newHSLimiter(total, perIP int) *hsLimiter {
	return &hsLimiter{max: max(total, 1), perIP: max(perIP, 1)}
}

// admit registers c (from source key) and returns the entries evicted to
// make room. The caller must close their connections.
func (h *hsLimiter) admit(c net.Conn, key string) (e *hsEntry, victims []*hsEntry) {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, p := range h.pending {
		if p.key == key {
			n++
		}
	}
	if n >= h.perIP {
		victims = append(victims, h.evictLocked(func(p *hsEntry) bool { return p.key == key }))
	}
	if len(h.pending) >= h.max {
		victims = append(victims, h.evictLocked(func(*hsEntry) bool { return true }))
	}
	e = &hsEntry{conn: c, key: key}
	h.pending = append(h.pending, e)
	return e, victims
}

// evictLocked removes and returns the oldest matching entry, preferring one
// that has not sent its hello. The caller guarantees a match exists.
func (h *hsLimiter) evictLocked(match func(*hsEntry) bool) *hsEntry {
	idx := -1
	for i, p := range h.pending {
		if !match(p) {
			continue
		}
		if !p.helloed {
			idx = i
			break
		}
		if idx < 0 {
			idx = i
		}
	}
	v := h.pending[idx]
	h.pending = append(h.pending[:idx], h.pending[idx+1:]...)
	v.evicted, v.gone = true, true
	return v
}

func (h *hsLimiter) helloDone(e *hsEntry) {
	h.mu.Lock()
	e.helloed = true
	h.mu.Unlock()
}

// release removes e once its handshake has finished either way. It reports
// false if e had already been evicted: its connection is (being) closed and
// the handshake result must be discarded. After a true return e can no
// longer be evicted.
func (h *hsLimiter) release(e *hsEntry) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e.gone {
		return !e.evicted
	}
	e.gone = true
	for i, p := range h.pending {
		if p == e {
			h.pending = append(h.pending[:i], h.pending[i+1:]...)
			break
		}
	}
	return true
}

func (h *hsLimiter) wasEvicted(e *hsEntry) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return e.evicted
}

func (h *hsLimiter) len() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.pending)
}
