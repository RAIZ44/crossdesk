package proto

import (
	"math"
	"reflect"
	"testing"
)

func screensHello() Message {
	return Message{Type: THello, Version: Version, Name: "mac", OS: "darwin", PeerSide: SideRight, ScreenH: 1440, Pinned: true,
		Displays: []Rect{{0, 0, 2560, 1440}, {-1512, 458, 0, 1440}},
		Layout:   &Layout{Side: SideRight, Offset: -0.25, Scale: 0.8, Rev: 1_700_000_000_000}}
}

func TestHelloScreens(t *testing.T) {
	m := screensHello()
	b := Marshal(m)
	if got, err := Unmarshal(b); err != nil || !reflect.DeepEqual(got, m) {
		t.Fatalf("got %+v, %v", got, err)
	}
	plain := m
	plain.Displays, plain.Layout, plain.Pinned = nil, nil, false
	old := Marshal(plain)
	// An older peer sends exactly the original fields.
	if got, err := Unmarshal(old); err != nil || !reflect.DeepEqual(got, plain) {
		t.Fatalf("old Hello: got %+v, %v", got, err)
	}
	if string(b[:len(old)]) != string(old) {
		t.Fatal("the screen section must follow the original fields unchanged")
	}
	for i := len(old) + 1; i < len(b); i++ {
		if _, err := Unmarshal(b[:i]); err == nil {
			t.Fatalf("accepted a section cut at %d of %d", i, len(b))
		}
	}
}

func TestHelloRejectsInvalidScreens(t *testing.T) {
	for name, edit := range map[string]func(*Message){
		"NaN display":     func(m *Message) { m.Displays[0].MaxX = math.NaN() },
		"huge display":    func(m *Message) { m.Displays[0].MaxX = 1e12 },
		"empty display":   func(m *Message) { m.Displays[0].MaxX = 0 },
		"no side":         func(m *Message) { m.Layout.Side = SideNone },
		"infinite offset": func(m *Message) { m.Layout.Offset = math.Inf(1) },
		"zero scale":      func(m *Message) { m.Layout.Scale = 0 },
		"NaN scale":       func(m *Message) { m.Layout.Scale = math.NaN() },
		"overflowing rev": func(m *Message) { m.Layout.Rev = math.MaxInt64 },
		"nonpositive rev": func(m *Message) { m.Layout.Rev = 0 },
	} {
		m := screensHello()
		edit(&m)
		if _, err := Unmarshal(Marshal(m)); err == nil {
			t.Errorf("accepted %s", name)
		}
	}
}

func TestLayoutInverse(t *testing.T) {
	for _, l := range []Layout{
		{Side: SideRight, Offset: 0.3, Scale: 0.5, Rev: 1},
		{Side: SideTop, Offset: -2, Scale: 3, Rev: 9},
		{Side: SideBottom, Auto: true, Rev: 4},
	} {
		inv, back := l.Inverse(), l.Inverse().Inverse()
		if !inv.Valid() || inv.Side != l.Side.Opposite() || inv.Rev != l.Rev {
			t.Errorf("Inverse(%+v) = %+v", l, inv)
		}
		if back.Side != l.Side || back.Auto != l.Auto || math.Abs(back.Offset-l.Offset) > 1e-9 || math.Abs(back.Scale-l.Scale) > 1e-9 {
			t.Errorf("Inverse twice: %+v != %+v", back, l)
		}
	}
}

// Both machines must pick the same winner, each comparing from its own side.
func TestLayoutNewerAgrees(t *testing.T) {
	ls := []Layout{
		{Side: SideRight, Offset: 0.3, Scale: 0.7, Rev: 5},
		{Side: SideRight, Offset: 0.3, Scale: 0.9, Rev: 5},
		{Side: SideRight, Offset: -0.1, Scale: 0.7, Rev: 5},
		{Side: SideLeft, Offset: 0.3, Scale: 0.7, Rev: 5},
		{Side: SideTop, Auto: true, Rev: 5},
		{Side: SideRight, Auto: true, Rev: 5},
		{Side: SideBottom, Offset: 1, Scale: 1.3, Rev: 6},
	}
	for i, a := range ls {
		for j, b := range ls {
			ab, ba := a.Newer(b), b.Newer(a)
			if (i == j && ab) || (i != j && ab == ba) {
				t.Errorf("%+v vs %+v: %v, %v", a, b, ab, ba)
			}
			if got := a.Inverse().Newer(b.Inverse()); got != ab {
				t.Errorf("%+v vs %+v: the other machine disagrees", a, b)
			}
		}
		if a.Inverse().Inverse().Newer(a) || a.Newer(a.Inverse().Inverse()) {
			t.Errorf("rounding made %+v differ from itself", a)
		}
	}
}
