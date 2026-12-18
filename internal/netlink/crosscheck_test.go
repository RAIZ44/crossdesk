package netlink

import (
	"net"
	"strings"
	"testing"
	"time"

	"github.com/RAIZ44/crossdesk/internal/proto"
)

// Input overtakes bulk data, so the user can copy on the controlled machine
// and cross back before a large clipboard from the controller has arrived.
// That machine then queues its own (newer) clipboard while the peer's is
// still in flight; the late peer clipboard must not overwrite it, while the
// local one still reaches the peer. Both sides end up with the newer text,
// as they did when everything travelled in FIFO order.
func TestLocalClipboardSupersedesIncomingInFlight(t *testing.T) {
	tu := testTuning()
	snd, rcv, lb := sessionPair(t, tu, func(c net.Conn) net.Conn { return &throttledConn{Conn: c, rate: 2 << 20} })
	old := strings.Repeat("o", 1<<20) // ~0.5s on this link
	if err := snd.Send(proto.Message{Type: proto.TClipboard, Text: old}); err != nil {
		t.Fatal(err)
	}
	// The controlled side notices input (sent after the clipboard, arriving
	// first) and answers with its own clipboard while the old one is still
	// being received.
	if err := snd.Send(proto.Message{Type: proto.TMouseMove, DX: 5}); err != nil {
		t.Fatal(err)
	}
	if m := recvTimeout(t, rcv, 2*time.Second); m.Type != proto.TMouseMove {
		t.Fatalf("got %v first, want the overtaking MouseMove", m.Type)
	}
	waitFor(t, 2*time.Second, "first chunk received", func() bool {
		rcv.qmu.Lock()
		defer rcv.qmu.Unlock()
		return rcv.chunksIn > 0
	})
	if err := rcv.Send(proto.Message{Type: proto.TClipboard, Text: "newer"}); err != nil {
		t.Fatal(err)
	}
	if m := recvTimeout(t, snd, 2*time.Second); m.Type != proto.TClipboard || m.Text != "newer" {
		t.Fatalf("peer got %v %q, want the newer clipboard", m.Type, m.Text)
	}
	waitFor(t, 5*time.Second, "old clipboard dropped", func() bool { return lb.contains("dropping the peer's clipboard") })
	if err := snd.Send(proto.Message{Type: proto.TReleaseAll}); err != nil {
		t.Fatal(err)
	}
	if m := recvTimeout(t, rcv, 2*time.Second); m.Type != proto.TReleaseAll {
		t.Fatalf("got %v (%d bytes), want the superseded clipboard to be dropped", m.Type, len(m.Text))
	}
	if snd.isDone() || rcv.isDone() {
		t.Fatal("session died")
	}
}
