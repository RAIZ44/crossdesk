package core

import (
	"math"

	"github.com/RAIZ44/crossdesk/internal/platform"
	"github.com/RAIZ44/crossdesk/internal/proto"
)

// cornerGuard is the distance (native units) from either end of an outer edge
// segment within which OnEdge reports false, so that hot corners, the macOS
// menu-bar corners and the Windows Start/notification corners never trigger a
// switch.
const cornerGuard = 8.0

// edgeTolerance is how close (native units) the cursor must be to an outer
// display boundary to count as "on" it. With exclusive Max, the last pixel
// column of a display with MaxX=1920 is 1919, so p.X >= MaxX-1 is the edge.
const edgeTolerance = 1.0

// The helpers below project a point / rect onto the axis normal to a side
// ("normal" coordinate) and the axis along it ("along" / perpendicular span),
// so every algorithm is written once for all four sides.

func isVertical(side proto.Side) bool { return side == proto.SideLeft || side == proto.SideRight }

// along returns the coordinate of p measured along the side's edge.
func along(p platform.Point, side proto.Side) float64 {
	if isVertical(side) {
		return p.Y
	}
	return p.X
}

// span returns r's extent along the side's edge, [lo, hi).
func span(r platform.Rect, side proto.Side) (lo, hi float64) {
	if isVertical(side) {
		return r.MinY, r.MaxY
	}
	return r.MinX, r.MaxX
}

// outerLine returns the coordinate of r's boundary on side (exclusive for
// right/bottom).
func outerLine(r platform.Rect, side proto.Side) float64 {
	switch side {
	case proto.SideLeft:
		return r.MinX
	case proto.SideRight:
		return r.MaxX
	case proto.SideTop:
		return r.MinY
	default:
		return r.MaxY
	}
}

// outwardSign is +1 when moving outward through side increases the normal
// coordinate (right, bottom) and -1 otherwise.
func outwardSign(side proto.Side) float64 {
	if side == proto.SideLeft || side == proto.SideTop {
		return -1
	}
	return 1
}

// outwardDelta returns the component of (dx,dy) that points out through side.
func outwardDelta(side proto.Side, dx, dy float64) float64 {
	switch side {
	case proto.SideLeft:
		return -dx
	case proto.SideRight:
		return dx
	case proto.SideTop:
		return -dy
	case proto.SideBottom:
		return dy
	}
	return 0
}

// normalSpanContains reports whether coordinate v on the axis normal to side
// lies inside r.
func normalSpanContains(r platform.Rect, side proto.Side, v float64) bool {
	if isVertical(side) {
		return v >= r.MinX && v < r.MaxX
	}
	return v >= r.MinY && v < r.MaxY
}

func validSide(side proto.Side) bool {
	return side >= proto.SideLeft && side <= proto.SideBottom
}

func finite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

// locate returns the index of the display containing p. Cursor positions are
// sometimes reported a fraction outside the exclusive Max boundary (e.g. macOS
// can report x == MaxX while pinned), so a point within edgeTolerance of a
// display is attributed to it.
func locate(displays []platform.Rect, p platform.Point) int {
	for i, r := range displays {
		if r.Contains(p) {
			return i
		}
	}
	best, bestD := -1, math.Inf(1)
	for i, r := range displays {
		c := clampInto(r, p)
		d := math.Hypot(c.X-p.X, c.Y-p.Y)
		if d < bestD {
			best, bestD = i, d
		}
	}
	if best >= 0 && bestD <= edgeTolerance {
		return best
	}
	return -1
}

// OnEdge reports whether p lies on the outer side edge of the display that
// contains it: within edgeTolerance of that boundary, that boundary lies on
// (within edgeTolerance of) the union bounding box's side line, it is not
// shared with another local display, and p is at least cornerGuard away from
// both ends of the outer edge segment.
//
// Only the outermost boundary can be a peer edge: an interior "step" between
// displays of different sizes (e.g. the part of a tall laptop screen's right
// edge below a shorter external display to its right) never is, because the
// peer physically sits beyond the outermost displays.
func OnEdge(displays []platform.Rect, p platform.Point, side proto.Side) bool {
	return onEdge(displays, p, side, cornerGuard)
}

func onEdge(displays []platform.Rect, p platform.Point, side proto.Side, guard float64) bool {
	if !validSide(side) || !finite(p.X) || !finite(p.Y) {
		return false
	}
	i := locate(displays, p)
	if i < 0 {
		return false
	}
	r := displays[i]
	switch side {
	case proto.SideRight:
		if p.X < r.MaxX-edgeTolerance {
			return false
		}
	case proto.SideLeft:
		if p.X >= r.MinX+edgeTolerance {
			return false
		}
	case proto.SideBottom:
		if p.Y < r.MaxY-edgeTolerance {
			return false
		}
	case proto.SideTop:
		if p.Y >= r.MinY+edgeTolerance {
			return false
		}
	}
	line := outerLine(r, side)
	if !onOuterLine(displays, r, side) {
		return false
	}
	// A probe half a unit beyond the boundary: if another display contains it
	// at p's along-coordinate, the edge is shared and the cursor simply moves
	// onto that display.
	probe := line + 0.5*outwardSign(side)
	a := along(p, side)
	lo, hi := span(r, side)
	if a < lo {
		a = lo
	} else if a >= hi {
		a = hi - 1
	}
	for j, d := range displays {
		if j == i {
			continue
		}
		dlo, dhi := span(d, side)
		if a >= dlo && a < dhi && normalSpanContains(d, side, probe) {
			return false
		}
	}
	if guard <= 0 {
		return true
	}
	slo, shi := edgeSegment(displays, i, side, line, probe, a)
	g := guard
	if q := (shi - slo) / 4; q < g {
		g = q
	}
	return a >= slo+g && a < shi-g
}

// edgeSegment returns the extent [lo,hi) of the contiguous outer edge segment
// through along-coordinate a on display i's side boundary. Displays whose
// side boundary lies on the same line extend the segment (a junction between
// two stacked monitors of equal width is not a corner); displays beyond the
// line cut it.
func edgeSegment(displays []platform.Rect, i int, side proto.Side, line, probe, a float64) (lo, hi float64) {
	lo, hi = span(displays[i], side)
	for changed := true; changed; {
		changed = false
		for j, d := range displays {
			if j == i || math.Abs(outerLine(d, side)-line) >= edgeTolerance {
				continue
			}
			dlo, dhi := span(d, side)
			if dlo <= hi && dhi >= lo && (dlo < lo || dhi > hi) {
				lo, hi = math.Min(lo, dlo), math.Max(hi, dhi)
				changed = true
			}
		}
	}
	for _, d := range displays {
		if !normalSpanContains(d, side, probe) {
			continue
		}
		dlo, dhi := span(d, side)
		if dhi <= a && dhi > lo {
			lo = dhi
		}
		if dlo > a && dlo < hi {
			hi = dlo
		}
	}
	return lo, hi
}

// onOuterLine reports whether r's side boundary lies within edgeTolerance of
// the union bounding box's side line.
func onOuterLine(displays []platform.Rect, r platform.Rect, side proto.Side) bool {
	return math.Abs(outerLine(r, side)-outerLine(bounds(displays), side)) <= edgeTolerance
}

// normalCoord returns p's coordinate on the axis normal to side.
func normalCoord(p platform.Point, side proto.Side) float64 {
	if isVertical(side) {
		return p.X
	}
	return p.Y
}

// bounds returns the union bounding box of displays.
func bounds(displays []platform.Rect) platform.Rect {
	b := displays[0]
	for _, r := range displays[1:] {
		b.MinX = math.Min(b.MinX, r.MinX)
		b.MinY = math.Min(b.MinY, r.MinY)
		b.MaxX = math.Max(b.MaxX, r.MaxX)
		b.MaxY = math.Max(b.MaxY, r.MaxY)
	}
	return b
}

// EdgeFrac returns p's position along side in [0,1], relative to the extent
// of the union bounding box of all displays on the axis along that side
// (0 = top for left/right, 0 = left for top/bottom).
func EdgeFrac(displays []platform.Rect, p platform.Point, side proto.Side) float64 {
	if len(displays) == 0 || !validSide(side) {
		return 0.5
	}
	lo, hi := span(bounds(displays), side)
	ext := hi - lo
	a := along(p, side)
	if !(ext > 0) || !finite(a) {
		return 0.5
	}
	return clamp01((a - lo) / ext)
}

func clamp01(f float64) float64 {
	switch {
	case math.IsNaN(f):
		return 0.5
	case f < 0:
		return 0
	case f > 1:
		return 1
	}
	return f
}

// EntryPoint returns the point where a cursor entering through side at frac
// should appear: 1-2 units inside the outermost side boundary at the
// along-coordinate implied by frac (relative to the union bounding box). Only
// displays whose side boundary is the outermost one (see OnEdge) are
// candidates; if none of them spans that coordinate, the nearest one is used
// and the coordinate is clamped into it.
func EntryPoint(displays []platform.Rect, side proto.Side, frac float64) platform.Point {
	if len(displays) == 0 {
		return platform.Point{}
	}
	if !validSide(side) {
		return center(displays[primaryIndex(displays)])
	}
	frac = clamp01(frac)
	blo, bhi := span(bounds(displays), side)
	a := blo + frac*(bhi-blo)

	best := -1
	bestDist := math.Inf(1)
	for i, d := range displays {
		if !onOuterLine(displays, d, side) {
			continue
		}
		lo, hi := span(d, side)
		var dist float64
		switch {
		case a < lo:
			dist = lo - a
		case a > hi-1:
			dist = a - (hi - 1)
		}
		if dist < 0 {
			dist = 0
		}
		if best < 0 || dist < bestDist ||
			(dist == bestDist && outwardSign(side)*(outerLine(d, side)-outerLine(displays[best], side)) > 0) {
			best, bestDist = i, dist
		}
	}
	d := displays[best]
	lo, hi := span(d, side)
	a = math.Max(lo, math.Min(a, math.Max(lo, hi-1)))

	var n float64
	switch side {
	case proto.SideRight:
		n = math.Max(d.MinX, d.MaxX-2)
	case proto.SideLeft:
		n = math.Min(d.MinX+1, math.Max(d.MinX, d.MaxX-1))
	case proto.SideBottom:
		n = math.Max(d.MinY, d.MaxY-2)
	case proto.SideTop:
		n = math.Min(d.MinY+1, math.Max(d.MinY, d.MaxY-1))
	}
	if isVertical(side) {
		return platform.Point{X: n, Y: a}
	}
	return platform.Point{X: a, Y: n}
}

// clampInto returns the point of r nearest to p. Max is exclusive, so the
// result is pulled one unit inside the Max boundary (the last pixel).
func clampInto(r platform.Rect, p platform.Point) platform.Point {
	maxX := math.Max(r.MinX, r.MaxX-1)
	maxY := math.Max(r.MinY, r.MaxY-1)
	return platform.Point{
		X: math.Max(r.MinX, math.Min(p.X, maxX)),
		Y: math.Max(r.MinY, math.Min(p.Y, maxY)),
	}
}

// Clamp returns p if it lies inside some display, otherwise the nearest point
// inside any display. With no displays it returns p unchanged.
func Clamp(displays []platform.Rect, p platform.Point) platform.Point {
	if len(displays) == 0 {
		return p
	}
	if !finite(p.X) || !finite(p.Y) {
		return center(displays[primaryIndex(displays)])
	}
	for _, r := range displays {
		if r.Contains(p) {
			return p
		}
	}
	var best platform.Point
	bestD := math.Inf(1)
	for _, r := range displays {
		c := clampInto(r, p)
		dx, dy := c.X-p.X, c.Y-p.Y
		if d := dx*dx + dy*dy; d < bestD {
			best, bestD = c, d
		}
	}
	return best
}

// inAny reports whether p lies inside at least one display.
func inAny(displays []platform.Rect, p platform.Point) bool {
	for _, r := range displays {
		if r.Contains(p) {
			return true
		}
	}
	return false
}

// primaryIndex returns the index of the primary display: on both macOS and
// Windows the primary (main) display has its top-left corner at the global
// origin. Falls back to the first display.
func primaryIndex(displays []platform.Rect) int {
	for i, r := range displays {
		if r.Contains(platform.Point{}) {
			return i
		}
	}
	return 0
}

func center(r platform.Rect) platform.Point {
	return platform.Point{X: math.Floor((r.MinX + r.MaxX) / 2), Y: math.Floor((r.MinY + r.MaxY) / 2)}
}
