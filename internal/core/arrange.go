package core

import (
	"cmp"
	"math"
	"slices"

	"github.com/RAIZ44/crossdesk/internal/platform"
	"github.com/RAIZ44/crossdesk/internal/proto"
)

// An arrangement must leave one continuous stretch where the screens touch, of
// at least minContact of the shorter edge and minContactUnits (native units,
// more than two corner guards) on both machines. Otherwise, e.g. after a
// monitor was unplugged, the two edges are matched end to end, so the pointer
// can always get across and back. Both machines reach the same answer.
const (
	minContact      = 0.05
	minContactUnits = 24.0
)

// Screens describes the displays of both machines.
type Screens struct {
	Mine      []platform.Rect
	Side      proto.Side // where the peer is, as used now
	Pinned    bool       // --peer-side on either machine decides Side
	Layout    *proto.Layout
	Connected bool // the fields below describe a live peer
	PeerName  string
	PeerOS    string
	PeerH     float64         // primary display height, from every version
	Peer      []platform.Rect // empty when the peer's version doesn't send them
}

// SetLayout applies an arrangement edited on this machine while Run is
// active, and passes it on to the peer. Safe for concurrent use. An
// arrangement no newer than the current one is ignored.
func (c *Core) SetLayout(l proto.Layout) { c.newLayout.Store(&l) }

// mySide is where I believe the peer is: a side forced for this run on either
// machine, then the arrangement, then my own setting. SideNone = ask the peer.
func (c *Core) mySide() proto.Side {
	switch {
	case c.cfg.PinSide:
		return c.cfg.PeerSide
	case c.peerPin != proto.SideNone:
		return c.peerPin.Opposite()
	case c.layout != nil:
		return c.layout.Side
	}
	return c.cfg.PeerSide
}

// layoutInUse is my arrangement, or the peer's own while only the peer forces
// a side: it ignores arrangements with another side, which mine may be.
func (c *Core) layoutInUse() *proto.Layout {
	if !c.cfg.PinSide && c.peerPin != proto.SideNone {
		return c.peerPinLayout
	}
	return c.layout
}

func (c *Core) applyLayout(l proto.Layout, fromPeer bool) {
	bumped := false
	if old := c.layout; fromPeer && old != nil && l.Rev == old.Rev && l.Side != old.Side &&
		!l.Newer(*old) && !old.Newer(l) && c.myOS+"/"+c.cfg.Name < c.peerOS+"/"+c.peerName {
		// Both machines say e.g. "the peer is on my right", with the same Rev.
		// Nothing in the arrangements can decide that, so one machine yields.
		l.Rev++
		bumped = true
	}
	if !l.Valid() || (c.layout != nil && !l.Newer(*c.layout)) {
		return
	}
	if c.cfg.PinSide && l.Side != c.cfg.PeerSide {
		c.logf("core: ignoring an arrangement with the peer to my %s: --peer-side %s is set", l.Side, c.cfg.PeerSide)
		return
	}
	// While I force a side the peer uses my copy, so tell it what I adopt.
	reply := !fromPeer || bumped || c.cfg.PinSide
	if old := c.layout; fromPeer && old != nil && l.Auto && !old.Auto && l.Side == old.Side {
		// The peer was only told the side, e.g. by its installer. Keep the
		// exact arrangement, as the newer of the two.
		merged := *old
		merged.Rev = l.Rev + 1
		if merged.Valid() {
			l, reply = merged, true
		}
	}
	c.layout = &l
	c.logf("core: screen arrangement updated: peer is to my %s", l.Side)
	if c.sess != nil && c.peerHello {
		c.side = c.mySide()
		c.readyA.Store(true)
	}
	if reply && c.sess != nil {
		c.sendHello()
	}
	if fromPeer && c.cfg.OnLayout != nil {
		c.cfg.OnLayout(l)
	}
	c.reportScreens()
}

func (c *Core) reportScreens() {
	if c.cfg.OnScreens == nil {
		return
	}
	s := Screens{Mine: slices.Clone(c.displays), Side: c.mySide(), Pinned: c.cfg.PinSide || c.peerPin != proto.SideNone, Layout: c.layout}
	if c.sess != nil && c.peerHello {
		s.Connected, s.Side = true, c.side
		s.PeerName, s.PeerOS, s.PeerH = c.peerName, c.peerOS, c.peerH
		s.Peer = slices.Clone(c.peerScreens)
	}
	c.cfg.OnScreens(s)
}

// crossing maps p, a point on my peer edge, to the peer's edge. frac is the
// position along the peer's edge (what Enter and Leave carry) and meets
// reports whether the peer's screens are next to mine at p at all.
func (c *Core) crossing(p platform.Point) (frac float64, meets bool) {
	l := c.layoutInUse()
	if l == nil || l.Auto || l.Side != c.side {
		return EdgeFrac(c.displays, p, c.side), true
	}
	return arrangedFrac(c.displays, c.peerScreens, *l, p)
}

// arrangedFrac works in my native units, along the shared edge. The geometry
// in cmd/crossdesk/arrange.html must match it.
func arrangedFrac(mine, peer []platform.Rect, l proto.Layout, p platform.Point) (frac float64, meets bool) {
	matched := func() (float64, bool) { return EdgeFrac(mine, p, l.Side), true }
	if len(mine) == 0 || len(peer) == 0 {
		return matched()
	}
	myH := mine[primaryIndex(mine)].H()
	unit := myH / peer[primaryIndex(peer)].H() * l.Scale // one peer unit in mine
	mlo, mhi := span(bounds(mine), l.Side)
	plo, phi := span(bounds(peer), l.Side)
	length := (phi - plo) * unit
	start := mlo + l.Offset*myH

	// Bounding boxes can touch where neither machine has a screen, so compare
	// the real edges.
	a := along(p, l.Side)
	longest := 0.0
	for _, m := range outerSegments(mine, l.Side) {
		for _, q := range outerSegments(peer, l.Side.Opposite()) {
			lo := math.Max(m[0], start+(q[0]-plo)*unit)
			hi := math.Min(m[1], start+(q[1]-plo)*unit)
			longest = math.Max(longest, hi-lo)
			meets = meets || (a >= lo && a < hi)
		}
	}
	need := math.Max(minContact*math.Min(mhi-mlo, length), minContactUnits*math.Max(1, unit))
	if !(longest >= need) {
		return matched()
	}
	return clamp01((a - start) / length), meets
}

// outerSegments returns the extents along side's edge where a display lies on
// the outermost line (see OnEdge). Touching displays share a segment.
func outerSegments(displays []platform.Rect, side proto.Side) [][2]float64 {
	var segs [][2]float64
	for _, d := range displays {
		if onOuterLine(displays, d, side) {
			lo, hi := span(d, side)
			segs = append(segs, [2]float64{lo, hi})
		}
	}
	slices.SortFunc(segs, func(a, b [2]float64) int { return cmp.Compare(a[0], b[0]) })
	out := segs[:0]
	for _, s := range segs {
		if n := len(out); n > 0 && s[0] <= out[n-1][1] {
			out[n-1][1] = math.Max(out[n-1][1], s[1])
		} else {
			out = append(out, s)
		}
	}
	return out
}

func toProto(rs []platform.Rect) []proto.Rect {
	out := make([]proto.Rect, len(rs))
	for i, r := range rs {
		out[i] = proto.Rect(r)
	}
	return out
}

func fromProto(rs []proto.Rect) []platform.Rect {
	out := make([]platform.Rect, len(rs))
	for i, r := range rs {
		out[i] = platform.Rect(r)
	}
	return out
}
