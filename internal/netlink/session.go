// Package netlink provides peer discovery and an authenticated, encrypted,
// heartbeat-monitored message transport between two Crossdesk nodes.
// See docs/ARCHITECTURE.md ("netlink API") for the full contract.
package netlink

import (
	"context"
	"io"

	"github.com/RAIZ44/crossdesk/internal/proto"
)

// Config configures a Link.
type Config struct {
	Passphrase string // shared secret; required, >= 8 chars
	Port       int    // TCP listen port (default 24800); UDP discovery uses Port+1
	Peer       string // optional "host" or "host:port"; if set, dial it
	Name       string // human-readable node name (hostname)
	Discovery  bool   // UDP broadcast beacons + auto-dial
	Logf       func(format string, args ...any)
}

const DefaultPort = 24800

// Session is one live authenticated connection to the peer.
type Session interface {
	// Send is safe for concurrent use and never blocks. Clipboard messages
	// are low priority: only the newest pending one is kept and later input
	// may overtake it. A stalled peer gets the session closed.
	Send(m proto.Message) error
	// Recv must be called from a single goroutine. It returns an error once
	// the session is closed or the peer is lost. Heartbeats never surface.
	Recv() (proto.Message, error)
	Close() error
	// Done is closed when the session ends for any reason.
	Done() <-chan struct{}
	PeerName() string
	RemoteAddr() string

	// OpenStream opens a new Stream to the peer for bulk data (file
	// transfer) on its OWN TCP connection, so it never delays input. id is
	// chosen by the caller (random) and is visible to the receiver via
	// Stream.ID(). Fails if the session is closed or the peer can't be
	// reached within ctx.
	OpenStream(ctx context.Context, id uint64) (Stream, error)
	// Streams delivers streams the peer opened. Never closed; streams stop
	// arriving once Done is closed.
	Streams() <-chan Stream
}

// Stream is an authenticated, encrypted, reliable byte stream bound to one
// Session: it is authenticated with key material derived from that
// session's keys and is closed automatically when the session ends.
// Read/Write are not safe for concurrent use by multiple readers/writers,
// but one reader and one writer may run concurrently.
type Stream interface {
	io.Reader
	io.Writer
	// CloseWrite signals end of data: after draining, the peer's Read
	// returns io.EOF. The stream can still be read.
	CloseWrite() error
	// Close tears the stream down in both directions; a peer blocked in
	// Read/Write gets an error.
	Close() error
	ID() uint64
}
