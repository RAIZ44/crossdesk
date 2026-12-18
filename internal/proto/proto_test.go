package proto

import (
	"reflect"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	msgs := []Message{
		{Type: THello, Version: Version, Name: "mac", OS: "darwin", PeerSide: SideRight, ScreenH: 1117},
		{Type: TEnter, Frac: 0.25},
		{Type: TLeave, Frac: -1},
		{Type: TMouseMove, DX: 3.5, DY: -2},
		{Type: TButton, Button: 2, Down: true},
		{Type: TScroll, DX: 0, DY: 120},
		{Type: TKey, HID: 0xE3, Down: true},
		{Type: TClipboard, Text: "héllo 🌍"},
		{Type: TClipboard, Text: "hi", HTML: "<b>hi</b>", RTF: []byte(`{\rtf1 hi}`)},
		{Type: TDragStart, XferID: 42},
		{Type: TXferCancel, XferID: 42, Text: "too big"},
		{Type: TReleaseAll},
	}
	for _, m := range msgs {
		got, err := Unmarshal(Marshal(m))
		if err != nil {
			t.Fatalf("%v: %v", m.Type, err)
		}
		if !reflect.DeepEqual(got, m) {
			t.Fatalf("round trip mismatch:\n got %+v\nwant %+v", got, m)
		}
	}
}

func TestTruncated(t *testing.T) {
	b := Marshal(Message{Type: THello, Name: "abc", OS: "x"})
	for i := 0; i < len(b); i++ {
		if _, err := Unmarshal(b[:i]); err == nil {
			t.Fatalf("expected error for prefix len %d", i)
		}
	}
	if _, err := Unmarshal([]byte{200}); err == nil {
		t.Fatal("expected unknown type error")
	}
}

func TestSide(t *testing.T) {
	for _, s := range []Side{SideLeft, SideRight, SideTop, SideBottom} {
		if s.Opposite().Opposite() != s {
			t.Fatal(s)
		}
		p, err := ParseSide(s.String())
		if err != nil || p != s {
			t.Fatal(s, p, err)
		}
	}
}
