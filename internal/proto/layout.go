package proto

import (
	"encoding/binary"
	"errors"
	"math"
)

// Limits on what a Hello may carry about screens.
const (
	maxDisplays  = 32
	maxCoord     = 1e7
	maxOffset    = 100
	minSizeScale = 0.25
	maxSizeScale = 4
	// maxRev keeps revisions exact in float64 (JSON, JavaScript) and leaves
	// room to increment.
	maxRev = 1 << 52
)

// Rect is a display rectangle in its machine's native units (see
// platform.Rect, which this package cannot import).
type Rect struct{ MinX, MinY, MaxX, MaxY float64 }

func (r Rect) valid() bool {
	for _, v := range [...]float64{r.MinX, r.MinY, r.MaxX, r.MaxY} {
		if !(math.Abs(v) <= maxCoord) { // also rejects NaN
			return false
		}
	}
	return r.MaxX > r.MinX && r.MaxY > r.MinY
}

// Layout says where the peer's screens sit next to this machine's screens.
// Both machines hold the same arrangement, each from its own point of view
// (see Inverse), and the newer one wins (see Newer).
//
// Lengths are in units of this machine's primary display height, with both
// primary displays drawn equally tall at Scale 1. That survives resolution
// changes and matches how pointer motion is scaled between the machines.
type Layout struct {
	Side Side // which side of my screens the peer is on
	// Auto: only the side was chosen. The two edges are matched end to end
	// and Offset and Scale are ignored.
	Auto bool
	// Offset is how far the start (top or left end) of the peer's bounding
	// box lies beyond the start of mine, along the shared edge.
	Offset float64
	Scale  float64 // the peer's drawn size relative to mine
	Rev    int64   // Unix milliseconds of the edit, always increasing
}

func (l Layout) Valid() bool {
	if l.Side < SideLeft || l.Side > SideBottom || l.Rev <= 0 || l.Rev > maxRev {
		return false
	}
	return l.Auto || (math.Abs(l.Offset) <= maxOffset && l.Scale >= minSizeScale && l.Scale <= maxSizeScale)
}

// Inverse is the same arrangement seen from the other machine.
func (l Layout) Inverse() Layout {
	inv := Layout{Side: l.Side.Opposite(), Auto: l.Auto, Rev: l.Rev}
	if !l.Auto {
		inv.Offset, inv.Scale = -l.Offset/l.Scale, 1/l.Scale
	}
	return inv
}

// Newer reports whether l replaces old. Two edits can share a Rev, so ties are
// broken by content, seen from one side so that both machines agree.
func (l Layout) Newer(old Layout) bool {
	if l.Rev != old.Rev {
		return l.Rev > old.Rev
	}
	a, b := l.key(), old.key()
	for i := range a {
		if math.Abs(a[i]-b[i]) > 1e-6 { // Inverse rounds
			return a[i] > b[i]
		}
	}
	return false
}

func (l Layout) key() [4]float64 {
	if l.Side == SideLeft || l.Side == SideTop {
		l = l.Inverse()
	}
	if l.Auto {
		return [4]float64{float64(l.Side), 1}
	}
	return [4]float64{float64(l.Side), 0, l.Offset, l.Scale}
}

const (
	flagLayout = 1 << iota
	flagPinned
)

// The screen section follows the original Hello fields. Older versions
// ignore trailing bytes, and leave the section out of their own Hello.
func appendScreens(b []byte, m Message) []byte {
	if len(m.Displays) == 0 && m.Layout == nil && !m.Pinned {
		return b
	}
	f64 := func(v float64) { b = binary.LittleEndian.AppendUint64(b, math.Float64bits(v)) }
	ds := m.Displays[:min(len(m.Displays), maxDisplays)]
	b = append(b, byte(len(ds)))
	for _, d := range ds {
		f64(d.MinX)
		f64(d.MinY)
		f64(d.MaxX)
		f64(d.MaxY)
	}
	b = append(b, flagLayout*boolByte(m.Layout != nil)|flagPinned*boolByte(m.Pinned))
	if l := m.Layout; l != nil {
		b = append(b, byte(l.Side), boolByte(l.Auto))
		f64(l.Offset)
		f64(l.Scale)
		b = binary.LittleEndian.AppendUint64(b, uint64(l.Rev))
	}
	return b
}

func (r *reader) screens(m *Message) {
	if r.err != nil || len(r.b) == 0 {
		return
	}
	f64 := func() float64 { return math.Float64frombits(r.u64()) }
	n := int(r.u8())
	if n > maxDisplays {
		r.err = errors.New("proto: too many displays")
		return
	}
	for range n {
		d := Rect{f64(), f64(), f64(), f64()}
		if r.err == nil && !d.valid() {
			r.err = errors.New("proto: invalid display")
		}
		if r.err != nil {
			return
		}
		m.Displays = append(m.Displays, d)
	}
	flags := r.u8()
	m.Pinned = flags&flagPinned != 0
	if flags&flagLayout == 0 {
		return
	}
	l := Layout{Side: Side(r.u8()), Auto: r.u8() != 0, Offset: f64(), Scale: f64(), Rev: int64(r.u64())}
	if r.err == nil && !l.Valid() {
		r.err = errors.New("proto: invalid layout")
	}
	if r.err == nil {
		m.Layout = &l
	}
}
