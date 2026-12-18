package core

import (
	"math"
	"testing"

	"github.com/RAIZ44/crossdesk/internal/platform"
	"github.com/RAIZ44/crossdesk/internal/proto"
)

func rect(x, y, w, h float64) platform.Rect {
	return platform.Rect{MinX: x, MinY: y, MaxX: x + w, MaxY: y + h}
}

func pt(x, y float64) platform.Point { return platform.Point{X: x, Y: y} }

var (
	macMain = rect(0, 0, 1512, 982)
	// External display to the right of the Mac, shifted up by 200.
	macExt = rect(1512, -200, 1920, 1080)
)

func TestOnEdgeSingle(t *testing.T) {
	d := []platform.Rect{macMain}
	cases := []struct {
		p    platform.Point
		side proto.Side
		want bool
	}{
		{pt(1511, 491), proto.SideRight, true},
		{pt(1511.6, 491), proto.SideRight, true},
		{pt(1512, 491), proto.SideRight, true}, // reported on the exclusive boundary
		{pt(1510, 491), proto.SideRight, false},
		{pt(1511, 491), proto.SideLeft, false},
		{pt(0, 491), proto.SideLeft, true},
		{pt(0.5, 491), proto.SideLeft, true},
		{pt(1, 491), proto.SideLeft, false},
		{pt(700, 0), proto.SideTop, true},
		{pt(700, 981), proto.SideBottom, true},
		{pt(700, 980), proto.SideBottom, false},
		// Corner guard (8 units from both ends).
		{pt(1511, 0), proto.SideRight, false},
		{pt(1511, 7), proto.SideRight, false},
		{pt(1511, 8), proto.SideRight, true},
		{pt(1511, 973), proto.SideRight, true},
		{pt(1511, 974), proto.SideRight, false},
		{pt(1511, 981), proto.SideRight, false},
		{pt(0, 3), proto.SideLeft, false},
		{pt(3, 0), proto.SideTop, false},
		// Bad input.
		{pt(math.NaN(), 491), proto.SideRight, false},
		{pt(1511, 491), proto.SideNone, false},
		{pt(5000, 491), proto.SideRight, false},
	}
	for _, c := range cases {
		if got := OnEdge(d, c.p, c.side); got != c.want {
			t.Errorf("OnEdge(%v, %s) = %v, want %v", c.p, c.side, got, c.want)
		}
	}
	if OnEdge(nil, pt(0, 0), proto.SideLeft) {
		t.Error("OnEdge with no displays must be false")
	}
}

func TestOnEdgeMultiMonitor(t *testing.T) {
	d := []platform.Rect{macMain, macExt}
	cases := []struct {
		p    platform.Point
		side proto.Side
		want bool
	}{
		// Shared edge between main and ext is not an edge.
		{pt(1511, 500), proto.SideRight, false},
		{pt(1512, 500), proto.SideLeft, false},
		// Main's right edge below the ext display (ext ends at y=880) is an
		// interior step, not the outermost right edge: never a peer edge.
		{pt(1511, 950), proto.SideRight, false},
		{pt(1511, 885), proto.SideRight, false},
		{pt(1511, 980), proto.SideRight, false},
		// Ext's left edge above the main display (y<0) is a step too.
		{pt(1512, -100), proto.SideLeft, false},
		{pt(1512, -5), proto.SideLeft, false},
		// Main's left edge is the outermost left edge.
		{pt(0, 491), proto.SideLeft, true},
		// Ext right edge.
		{pt(3431, 300), proto.SideRight, true},
		{pt(3431, -195), proto.SideRight, false},
		// Tops: only ext's (y=-200) is outermost.
		{pt(100, 0), proto.SideTop, false},
		{pt(2000, -200), proto.SideTop, true},
		// Bottoms: only main's (y=982) is outermost.
		{pt(100, 981), proto.SideBottom, true},
		{pt(2000, 879), proto.SideBottom, false},
	}
	for _, c := range cases {
		if got := OnEdge(d, c.p, c.side); got != c.want {
			t.Errorf("OnEdge(%v, %s) = %v, want %v", c.p, c.side, got, c.want)
		}
	}
}

func TestOnEdgeStackedCollinear(t *testing.T) {
	// Two equal-width displays stacked: the junction on the right edge is
	// not a corner, so it is not guarded.
	d := []platform.Rect{rect(0, 0, 1000, 800), rect(0, 800, 1000, 800)}
	if !OnEdge(d, pt(999, 800), proto.SideRight) {
		t.Error("junction of collinear edges must be an edge")
	}
	if !OnEdge(d, pt(999, 799), proto.SideRight) {
		t.Error("junction of collinear edges must be an edge")
	}
	if OnEdge(d, pt(999, 4), proto.SideRight) || OnEdge(d, pt(999, 1597), proto.SideRight) {
		t.Error("outer corners must be guarded")
	}
	// The shared horizontal boundary is not a bottom/top edge.
	if OnEdge(d, pt(500, 799), proto.SideBottom) || OnEdge(d, pt(500, 800), proto.SideTop) {
		t.Error("shared horizontal boundary must not be an edge")
	}
}

func TestEdgeFrac(t *testing.T) {
	d := []platform.Rect{macMain}
	if f := EdgeFrac(d, pt(1511, 491), proto.SideRight); math.Abs(f-0.5) > 1e-9 {
		t.Errorf("frac = %v, want 0.5", f)
	}
	if f := EdgeFrac(d, pt(756, 0), proto.SideTop); math.Abs(f-0.5) > 1e-9 {
		t.Errorf("top frac = %v, want 0.5", f)
	}
	if f := EdgeFrac(d, pt(0, -50), proto.SideLeft); f != 0 {
		t.Errorf("frac clamps to 0, got %v", f)
	}
	if f := EdgeFrac(d, pt(0, 5000), proto.SideLeft); f != 1 {
		t.Errorf("frac clamps to 1, got %v", f)
	}
	// Multi-monitor: relative to the union bounding box (y from -200 to 982).
	md := []platform.Rect{macMain, macExt}
	want := (950.0 + 200) / 1182
	if f := EdgeFrac(md, pt(1511, 950), proto.SideRight); math.Abs(f-want) > 1e-9 {
		t.Errorf("multi frac = %v, want %v", f, want)
	}
	if f := EdgeFrac(nil, pt(1, 1), proto.SideRight); f != 0.5 {
		t.Errorf("no displays frac = %v, want 0.5", f)
	}
	if f := EdgeFrac(d, pt(1, math.NaN()), proto.SideRight); f != 0.5 {
		t.Errorf("NaN frac = %v, want 0.5", f)
	}
}

func TestEntryPoint(t *testing.T) {
	d := []platform.Rect{macMain}
	p := EntryPoint(d, proto.SideRight, 0.5)
	if p != pt(1510, 491) {
		t.Errorf("right entry = %v", p)
	}
	if OnEdge(d, p, proto.SideRight) {
		t.Error("entry point must sit inside the edge (not trigger)")
	}
	if p := EntryPoint(d, proto.SideLeft, 0); p != pt(1, 0) {
		t.Errorf("left entry frac 0 = %v", p)
	}
	if p := EntryPoint(d, proto.SideLeft, 1); p != pt(1, 981) {
		t.Errorf("left entry frac 1 = %v (must stay inside)", p)
	}
	if p := EntryPoint(d, proto.SideTop, 0.5); p != pt(756, 1) {
		t.Errorf("top entry = %v", p)
	}
	if p := EntryPoint(d, proto.SideBottom, 0.5); p != pt(756, 980) {
		t.Errorf("bottom entry = %v", p)
	}
	if p := EntryPoint(d, proto.SideRight, math.NaN()); p != pt(1510, 491) {
		t.Errorf("NaN frac entry = %v", p)
	}
	if p := EntryPoint(nil, proto.SideRight, 0.5); p != (platform.Point{}) {
		t.Errorf("no displays = %v", p)
	}
}

func TestEntryPointUneven(t *testing.T) {
	// Windows: 2560x1440 primary plus a 1920x1080 laptop on its left, bottom
	// aligned (y 360..1440). Entering through the left side.
	win := rect(0, 0, 2560, 1440)
	laptop := rect(-1920, 360, 1920, 1080)
	d := []platform.Rect{win, laptop}
	// frac 0.1 -> y=144: only the primary spans it, but its left edge is an
	// interior step; the entry goes to the outermost (laptop) edge, clamped.
	if p := EntryPoint(d, proto.SideLeft, 0.1); p != pt(-1919, 360) {
		t.Errorf("entry 0.1 = %v", p)
	}
	// frac 0.5 -> y=720: both span; the laptop is outermost.
	if p := EntryPoint(d, proto.SideLeft, 0.5); p != pt(-1919, 720) {
		t.Errorf("entry 0.5 = %v", p)
	}
	// Gap: nothing spans y=550 on the right; nearest is B (600..1100).
	a := rect(0, 0, 1000, 500)
	b := rect(1000, 600, 1000, 500)
	if p := EntryPoint([]platform.Rect{a, b}, proto.SideRight, 0.5); p != pt(1998, 600) {
		t.Errorf("gap entry = %v", p)
	}
	// Round trip: EdgeFrac of an entry point maps back to the same frac.
	for _, f := range []float64{0.3, 0.5, 0.77, 0.95} {
		p := EntryPoint(d, proto.SideLeft, f)
		if g := EdgeFrac(d, p, proto.SideLeft); math.Abs(g-f) > 1e-6 {
			t.Errorf("frac %v -> %v -> %v", f, p, g)
		}
	}
}

func TestClamp(t *testing.T) {
	d := []platform.Rect{macMain, macExt}
	cases := []struct{ in, want platform.Point }{
		{pt(100, 100), pt(100, 100)},
		{pt(-50, 100), pt(0, 100)},
		{pt(1600, -500), pt(1600, -200)},
		{pt(100, 2000), pt(100, 981)},
		{pt(1400, -100), pt(1400, 0)}, // above main, left of ext: nearer main
		{pt(5000, 300), pt(3431, 300)},
	}
	for _, c := range cases {
		got := Clamp(d, c.in)
		if got != c.want {
			t.Errorf("Clamp(%v) = %v, want %v", c.in, got, c.want)
		}
		if !inAny(d, got) {
			t.Errorf("Clamp(%v) = %v is not inside any display", c.in, got)
		}
	}
	if got := Clamp(nil, pt(3, 4)); got != pt(3, 4) {
		t.Errorf("Clamp with no displays = %v", got)
	}
	if got := Clamp(d, pt(math.Inf(1), 0)); !inAny(d, got) {
		t.Errorf("Clamp(Inf) = %v not inside", got)
	}
}

func TestStepEdgesAreNotPeerEdges(t *testing.T) {
	// Finding #11: Mac main display with a shorter external display to its
	// right; the peer is beyond the external display.
	mac := []platform.Rect{macMain, rect(1512, 0, 1920, 600)}
	for _, p := range []platform.Point{pt(1511, 700), pt(1511, 610), pt(1511, 900)} {
		if OnEdge(mac, p, proto.SideRight) {
			t.Errorf("OnEdge(%v, right) on an interior step", p)
		}
	}
	if !OnEdge(mac, pt(3431, 300), proto.SideRight) {
		t.Error("outermost right edge must be an edge")
	}
	// Windows: 2560x1440 primary and 1920x1080 to its right, top aligned;
	// the Mac is on the right.
	win := []platform.Rect{rect(0, 0, 2560, 1440), rect(2560, 0, 1920, 1080)}
	if OnEdge(win, pt(2559, 1300), proto.SideRight) {
		t.Error("primary's right edge below the second display is a step")
	}
	if !OnEdge(win, pt(4479, 500), proto.SideRight) {
		t.Error("outermost right edge must be an edge")
	}
	// The entry point never lands on the step either.
	for _, f := range []float64{0, 0.3, 0.8, 0.95, 1} {
		p := EntryPoint(win, proto.SideRight, f)
		if p.X < 2560 || !inAny(win, p) {
			t.Errorf("entry %v = %v, want on the outermost display", f, p)
		}
	}
	// Displays within 1 unit of the bounding line still count as outermost.
	near := []platform.Rect{rect(0, 0, 1000, 500), rect(0, 500, 999.5, 500)}
	if !OnEdge(near, pt(999, 700), proto.SideRight) || !OnEdge(near, pt(999, 200), proto.SideRight) {
		t.Error("near-collinear outer edges must both count")
	}
}
