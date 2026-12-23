package core

import (
	"encoding/json"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/RAIZ44/crossdesk/internal/platform"
	"github.com/RAIZ44/crossdesk/internal/proto"
)

func arranged(side proto.Side, offset, scale float64, rev int64) *proto.Layout {
	return &proto.Layout{Side: side, Offset: offset, Scale: scale, Rev: rev}
}

func TestArrangedFrac(t *testing.T) {
	mine := []platform.Rect{rect(0, 0, 2560, 1440)}
	peer := []platform.Rect{rect(0, 0, 1920, 1080)}
	for _, tc := range []struct {
		name  string
		l     *proto.Layout
		p     platform.Point
		frac  float64
		meets bool
	}{
		{"aligned", arranged(proto.SideRight, 0, 1, 1), pt(2559, 720), 0.5, true},
		{"peer lower, shared part", arranged(proto.SideRight, 0.5, 1, 1), pt(2559, 1080), 0.25, true},
		{"peer lower, above it", arranged(proto.SideRight, 0.5, 1, 1), pt(2559, 700), 0, false},
		{"peer higher, below it", arranged(proto.SideRight, -0.5, 1, 1), pt(2559, 730), 1, false},
		{"smaller peer", arranged(proto.SideRight, 0.25, 0.5, 1), pt(2559, 720), 0.5, true},
		{"smaller peer, beside it", arranged(proto.SideRight, 0.25, 0.5, 1), pt(2559, 200), 0, false},
		{"above, shifted right", arranged(proto.SideTop, 0.5, 1, 1), pt(720, 0), 0, true},
		{"no shared edge left falls back", arranged(proto.SideRight, 5, 1, 1), pt(2559, 720), 0.5, true},
	} {
		frac, meets := arrangedFrac(mine, peer, *tc.l, tc.p)
		if meets != tc.meets || math.Abs(frac-tc.frac) > 1e-9 {
			t.Errorf("%s: got %v, %v, want %v, %v", tc.name, frac, meets, tc.frac, tc.meets)
		}
	}
	if frac, meets := arrangedFrac(mine, nil, *arranged(proto.SideRight, 0.5, 1, 1), pt(2559, 360)); !meets || frac != 0.25 {
		t.Errorf("older peer without displays: got %v, %v", frac, meets)
	}
}

// Crossing out and straight back must land where the pointer started, from
// both points of view and for every side.
func TestArrangedRoundTrip(t *testing.T) {
	mine := []platform.Rect{rect(0, 0, 1512, 982), rect(1512, -200, 2560, 1440)}
	peer := []platform.Rect{rect(0, 0, 3840, 2160), rect(-1920, 300, 1920, 1080)}
	for _, side := range []proto.Side{proto.SideLeft, proto.SideRight, proto.SideTop, proto.SideBottom} {
		for _, offset := range []float64{-0.4, 0, 0.3} {
			for _, scale := range []float64{0.6, 1, 1.7} {
				l := *arranged(side, offset, scale, 1)
				lo, hi := span(bounds(mine), side)
				for a := lo; a < hi; a += 37 {
					p := pt(a, 0)
					if isVertical(side) {
						p = pt(0, a)
					}
					frac, meets := arrangedFrac(mine, peer, l, p)
					if !meets {
						continue
					}
					plo, phi := span(bounds(peer), side)
					there := plo + frac*(phi-plo)
					q := pt(there, 0)
					if isVertical(side) {
						q = pt(0, there)
					}
					back, _ := arrangedFrac(peer, mine, l.Inverse(), q)
					if got := lo + back*(hi-lo); math.Abs(got-a) > 1e-6 {
						t.Fatalf("%s offset %v scale %v: %v came back at %v", side, offset, scale, a, got)
					}
				}
			}
		}
	}
}

func TestArrangementSyncsAndMoves(t *testing.T) {
	saved := make(chan proto.Layout, 4)
	mac, win := macConfig(), winConfig()
	win.OnLayout = func(l proto.Layout) { saved <- l }
	p := startSharingPair(t, mac, win, nil)

	// The PC goes above the Mac, although its own setup said "left".
	p.source.core.SetLayout(*arranged(proto.SideTop, 0, 1, 10))
	got := <-saved
	if got.Side != proto.SideBottom || got.Rev != 10 {
		t.Fatalf("peer saved %+v", got)
	}
	p.source.settle()
	p.source.plat.move(756, 0, 0, -5)
	p.source.waitState(StateControlling)
	p.target.waitState(StateControlled)
	if c := p.target.plat.cur(); c.Y < 1430 {
		t.Fatalf("entered at %v, want the PC's bottom edge", c)
	}
	p.source.plat.move(756, 491, 0, -100)
	p.source.plat.move(756, 491, 0, 400)
	p.source.waitState(StateLocal)
	p.target.waitState(StateLocal)
	if c := p.source.plat.cur(); math.Abs(c.X-756) > 1 || c.Y > 5 {
		t.Fatalf("returned at %v, want (756, 1)", c)
	}

	// A stale edit must not undo a newer one.
	p.source.core.SetLayout(*arranged(proto.SideLeft, 0, 1, 9))
	eventually(t, "stale edit taken", func() bool { return p.source.core.newLayout.Load() == nil })
	p.source.settle()
	if n := p.source.logContains("arrangement updated"); n != 1 {
		t.Fatalf("arrangement applied %d times", n)
	}
}

func TestNewerSavedArrangementWinsOnConnect(t *testing.T) {
	for name, newer := range map[string]string{"source newer": "mac", "target newer": "win"} {
		t.Run(name, func(t *testing.T) {
			saved := make(chan proto.Layout, 2)
			mac, win := macConfig(), winConfig()
			mac.Layout, win.Layout = arranged(proto.SideRight, 0.2, 1, 5), arranged(proto.SideTop, 0, 1, 5)
			if newer == "mac" {
				mac.Layout.Rev = 6
				win.OnLayout = func(l proto.Layout) { saved <- l }
			} else {
				win.Layout.Rev = 6
				mac.OnLayout = func(l proto.Layout) { saved <- l }
			}
			startSharingPair(t, mac, win, nil)
			want := proto.SideLeft
			if newer == "win" {
				want = proto.SideBottom
			}
			if l := <-saved; l.Side != want || l.Rev != 6 {
				t.Fatalf("adopted %+v, want side %s", l, want)
			}
		})
	}
}

func TestNoCrossingBesideTheOtherScreen(t *testing.T) {
	mac := macConfig()
	mac.Layout = arranged(proto.SideRight, 0.5, 1, 1) // the PC starts halfway down
	p := startSharingPair(t, mac, winConfig(), nil)
	p.source.plat.move(1511, 300, 20, 0)
	p.source.settle()
	if p.source.core.State() != StateLocal {
		t.Fatal("crossed where there is no screen")
	}
	p.source.plat.move(1511, 736, 20, 0)
	p.source.waitState(StateControlling)
	p.target.waitState(StateControlled)
	if c := p.target.plat.cur(); math.Abs(c.Y-359) > 2 {
		t.Fatalf("entered at %v, want a quarter of the way down", c)
	}
	// On the PC, only the top half touches the Mac.
	p.target.clk.Advance(leaveGuardTime)
	p.source.plat.move(756, 491, 0, 400)
	p.source.plat.move(756, 491, -200, 0)
	p.inputBarrier(t)
	if p.target.core.State() != StateControlled {
		t.Fatal("left where there is no screen")
	}
	p.source.plat.move(756, 491, 0, -500)
	p.source.plat.move(756, 491, -200, 0)
	p.source.waitState(StateLocal)
}

func TestPinnedSideIgnoresOtherArrangements(t *testing.T) {
	cfg := macConfig()
	cfg.PinSide = true
	cfg.Layout = arranged(proto.SideTop, 0, 1, 1)
	h := startCore(t, newFakePlat("darwin", macMain), cfg)
	h.connect()
	h.peer.Send(proto.Message{Type: proto.THello, Version: proto.Version, OS: "windows", ScreenH: 1440,
		Displays: []proto.Rect{{MaxX: 2560, MaxY: 1440}}, Layout: arranged(proto.SideTop, 0, 1, 9)})
	eventually(t, "hello", h.core.readyA.Load)
	h.cross(491)
}

func TestPeerFollowsPinnedSide(t *testing.T) {
	mac, win := macConfig(), winConfig()
	mac.PinSide = true
	win.PeerSide = proto.SideNone
	win.Layout = arranged(proto.SideTop, 0, 1, 9)
	p := startSharingPair(t, mac, win, nil)
	p.source.plat.move(1511, 491, 20, 0)
	p.source.waitState(StateControlling)
	p.target.waitState(StateControlled)
	if c := p.target.plat.cur(); c.X > 5 {
		t.Fatalf("entered at %v, want the PC's left edge", c)
	}
	p.target.clk.Advance(leaveGuardTime)
	p.source.plat.move(756, 491, 400, 0)
	p.source.plat.move(756, 491, -900, 0)
	p.source.waitState(StateLocal)
}

// Installing on the second computer asks for the side again. That must not
// flatten an exact arrangement made before.
func TestSideAloneKeepsExactArrangement(t *testing.T) {
	savedMac, savedWin := make(chan proto.Layout, 4), make(chan proto.Layout, 4)
	mac, win := macConfig(), winConfig()
	mac.Layout = arranged(proto.SideRight, 0.4, 0.8, 5)
	win.Layout = &proto.Layout{Side: proto.SideLeft, Auto: true, Rev: 20}
	mac.OnLayout = func(l proto.Layout) { savedMac <- l }
	win.OnLayout = func(l proto.Layout) { savedWin <- l }
	startSharingPair(t, mac, win, nil)
	if l := <-savedMac; l != *arranged(proto.SideRight, 0.4, 0.8, 21) {
		t.Fatalf("Mac kept %+v", l)
	}
	if l := <-savedWin; l.Auto || l.Side != proto.SideLeft || l.Rev != 21 {
		t.Fatalf("PC adopted %+v", l)
	}
}

func TestEqualRevsConverge(t *testing.T) {
	mac, win := macConfig(), winConfig()
	for _, theirs := range []*proto.Layout{
		arranged(proto.SideTop, 0, 1, 5),
		arranged(proto.SideRight, 0, 1, 5), // both say "on my right"
	} {
		mac.Layout, win.Layout = arranged(proto.SideRight, 0, 1, 5), theirs
		p := startSharingPair(t, mac, win, nil)
		for range 5 { // let replies to replies arrive
			p.source.settle()
			p.target.settle()
			time.Sleep(5 * time.Millisecond)
		}
		p.source.stop()
		p.target.stop()
		if a, b := p.source.core.side, p.target.core.side; a != b.Opposite() {
			t.Fatalf("Mac has the PC on its %s, the PC has the Mac on its %s", a, b)
		}
		if a, b := p.source.core.layout, p.target.core.layout; a.Rev != b.Rev {
			t.Fatalf("different arrangements: %+v, %+v", a, b)
		}
	}
}

// The side forced on the Mac comes with the Mac's exact arrangement, even if
// the PC has a newer one for another side.
func TestPinnedArrangementUsedByBoth(t *testing.T) {
	mac, win := macConfig(), winConfig()
	mac.PinSide = true
	mac.Layout, win.Layout = arranged(proto.SideRight, 0.5, 1, 5), arranged(proto.SideTop, 0, 1, 9)
	p := startSharingPair(t, mac, win, nil)
	p.source.plat.move(1511, 736, 20, 0)
	p.source.waitState(StateControlling)
	p.target.waitState(StateControlled)
	p.target.clk.Advance(leaveGuardTime)
	p.source.plat.move(756, 491, 300, 0)
	p.source.plat.move(756, 491, -900, 0)
	p.source.waitState(StateLocal)
	if c := p.source.plat.cur(); math.Abs(c.Y-736) > 2 {
		t.Fatalf("returned at %v, want y=736", c)
	}
}

// canCross counts the edge points of a machine from which it can cross.
func canCross(mine, peer []platform.Rect, l proto.Layout) int {
	n := 0
	b := bounds(mine)
	lo, hi := span(b, l.Side)
	for a := lo; a < hi; a += 5 {
		p := pt(a, outerLine(b, l.Side)-0.5*(1+outwardSign(l.Side)))
		if isVertical(l.Side) {
			p = pt(p.Y, p.X)
		}
		if _, meets := arrangedFrac(mine, peer, l, p); meets && OnEdge(mine, p, l.Side) {
			n++
		}
	}
	return n
}

var towers = [][]platform.Rect{
	{rect(0, 0, 1512, 982)},
	{rect(0, 0, 2560, 1440)},
	{rect(0, 0, 1512, 982), rect(1512, -1200, 1920, 1080)},
	{rect(0, 0, 1512, 982), rect(-300, -1440, 2560, 1440)},
	{rect(0, 0, 1920, 1080), rect(1920, 700, 1080, 1920), rect(-1280, -500, 1280, 1024)},
	{rect(0, 0, 3840, 2160), rect(3840, 1800, 1280, 1024)},
}

func TestNeverStuckOnOneSide(t *testing.T) {
	// The Mac's laptop is beside the PC, but its monitor sticks out further.
	l := *arranged(proto.SideRight, 1.35, 0.8, 1)
	if a, b := canCross(towers[2], towers[1], l), canCross(towers[1], towers[2], l.Inverse()); a == 0 || b == 0 {
		t.Fatalf("crossing points: %d out, %d back", a, b)
	}
	rnd := rand.New(rand.NewPCG(1, 2))
	for range 1000 {
		mine, peer := towers[rnd.IntN(len(towers))], towers[rnd.IntN(len(towers))]
		l := *arranged(proto.Side(1+rnd.IntN(4)), rnd.Float64()*6-3, 0.25+rnd.Float64()*3.75, 1)
		if a, b := canCross(mine, peer, l), canCross(peer, mine, l.Inverse()); a == 0 || b == 0 {
			t.Fatalf("%v / %v, %+v: %d crossing points out, %d back", mine, peer, l, a, b)
		}
	}
}

// The arrange page draws where the pointer crosses with its own copy of the
// geometry. Compare the two.
func TestArrangePageGeometry(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	page, err := os.ReadFile("../../cmd/crossdesk/arrange.html")
	if err != nil {
		t.Fatal(err)
	}
	_, code, ok1 := strings.Cut(string(page), "// ---- geometry.")
	code, _, ok2 := strings.Cut(code, "// ---- drawing ----")
	if !ok1 || !ok2 {
		t.Fatal("geometry section not found")
	}
	type testCase struct {
		Mine, Peer    []platform.Rect
		Side          string
		Offset, Scale float64
	}
	type result struct {
		Raw, Placed struct {
			Along  float64
			Parts  [][2]float64
			Enough bool
		}
	}
	rnd := rand.New(rand.NewPCG(3, 4))
	cases := make([]testCase, 1500)
	for i := range cases {
		cases[i] = testCase{towers[rnd.IntN(len(towers))], towers[rnd.IntN(len(towers))],
			proto.Side(1 + rnd.IntN(4)).String(), rnd.Float64()*6 - 3, 0.4 + rnd.Float64()*2.1}
	}
	in, err := json.Marshal(cases)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(node, "-")
	cmd.Stdin = strings.NewReader(`"use strict";
let state, geo;
const SIDES = ['left', 'right', 'top', 'bottom'], vertical = s => s === 'left' || s === 'right';
//` + code + `
console.log(JSON.stringify(` + string(in) + `.map(c => {
  state = {me: {displays: c.Mine}, peer: {displays: c.Peer}};
  geo = {me: box(c.Mine), peer: box(c.Peer), myH: primaryHeight(c.Mine), peerH: primaryHeight(c.Peer)};
  const look = pl => { const k = contact(pl); return {Along: pl.along, Parts: k.parts, Enough: k.enough}; };
  const along = c.Offset * geo.myH;
  return {Raw: look({side: c.Side, along, scale: c.Scale}), Placed: look(placeAt(c.Side, along, c.Scale, 0))};
})));`)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	var got []result
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	for i, c := range cases {
		side, _ := proto.ParseSide(c.Side)
		if !got[i].Placed.Enough {
			t.Fatalf("the page allows %+v at %v, where the screens don't touch", c, got[i].Placed.Along)
		}
		l := *arranged(side, c.Offset, c.Scale, 1)
		lo, hi := span(bounds(c.Mine), side)
		for a := lo + 0.37; a < hi; a += 13 {
			p := pt(a, 0)
			if isVertical(side) {
				p = pt(0, a)
			}
			_, meets := arrangedFrac(c.Mine, c.Peer, l, p)
			want := !got[i].Raw.Enough
			for _, part := range got[i].Raw.Parts {
				want = want || (a-lo >= part[0] && a-lo < part[1])
			}
			if meets != want {
				t.Fatalf("%+v at %v: crossing %v, but the page shows %v", c, a, meets, want)
			}
		}
	}
}

func TestScreensReported(t *testing.T) {
	seen := make(chan Screens, 16)
	mac := macConfig()
	mac.OnScreens = func(s Screens) { seen <- s }
	p := startSharingPair(t, mac, winConfig(), nil)
	if s := <-seen; s.Connected || len(s.Mine) != 1 {
		t.Fatalf("at start: %+v", s)
	}
	if s := <-seen; !s.Connected || s.PeerName != "win" || s.PeerH != 1440 || len(s.Peer) != 1 || s.Peer[0].W() != 2560 {
		t.Fatalf("connected: %+v", s)
	}
	p.out.kill()
	if s := <-seen; s.Connected {
		t.Fatalf("after disconnect: %+v", s)
	}
}
