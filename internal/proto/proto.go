// Package proto defines the application messages exchanged between two
// Crossdesk nodes and their binary encoding. Transport security, framing and
// heartbeats live in package netlink; this package only (un)marshals payloads.
package proto

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

const Version = 2

// MaxText bounds clipboard payloads.
const MaxText = 4 << 20

// Side says where the peer's screen sits relative to this machine's screens.
type Side uint8

const (
	SideNone Side = iota
	SideLeft
	SideRight
	SideTop
	SideBottom
)

func (s Side) Opposite() Side {
	switch s {
	case SideLeft:
		return SideRight
	case SideRight:
		return SideLeft
	case SideTop:
		return SideBottom
	case SideBottom:
		return SideTop
	}
	return SideNone
}

func (s Side) String() string {
	return [...]string{"none", "left", "right", "top", "bottom"}[s%5]
}

func ParseSide(s string) (Side, error) {
	switch s {
	case "", "none":
		return SideNone, nil
	case "left":
		return SideLeft, nil
	case "right":
		return SideRight, nil
	case "top", "up", "above":
		return SideTop, nil
	case "bottom", "down", "below":
		return SideBottom, nil
	}
	return SideNone, fmt.Errorf("unknown side %q (want left|right|top|bottom)", s)
}

// ClipData is a clipboard snapshot. Any field may be empty.
type ClipData struct {
	Text  string   // UTF-8 plain text
	HTML  string   // HTML fragment as UTF-8 (no Windows CF_HTML header)
	RTF   []byte   // RTF document
	PNG   []byte   // bitmap image encoded as PNG
	Files []string // absolute local paths of copied files / folders
}

// Empty reports whether c holds nothing.
func (c ClipData) Empty() bool {
	return c.Text == "" && c.HTML == "" && len(c.RTF) == 0 && len(c.PNG) == 0 && len(c.Files) == 0
}

type Type uint8

const (
	// Hello is the first message each side sends on a new session.
	// Fields: Version, Name, OS, PeerSide (where the SENDER believes the
	// receiver's screen is relative to the sender; SideNone = unknown),
	// ScreenH (sender's primary display height in its native units), then
	// optionally Displays and Layout (see layout.go). Repeated on change.
	THello Type = iota + 1
	// Enter: controller -> controlled. "The cursor now enters your screen."
	// Frac in [0,1] = position along the entry edge (0 = top/left end).
	TEnter
	// Leave: controlled -> controller. "The cursor left my screen back toward
	// you at Frac." Frac < 0 means "local user took over; stop controlling
	// me" (controller ungrabs without warping).
	// Leave may also be sent controller -> controlled (always Frac < 0):
	// "I withdrew (hotkey/shutdown); stop being controlled" — the receiver
	// releases injected input, goes Local and, as the side the user is
	// leaving, syncs its clipboard back.
	TLeave
	// MouseMove: DX, DY relative motion in the SENDER's native units.
	TMouseMove
	// Button: Button (platform.Button value), Down.
	TButton
	// Scroll: DX, DY wheel units (120 = one notch), see platform.Event.
	TScroll
	// Key: HID usage, Down.
	TKey
	// Clipboard: Text (UTF-8).
	TClipboard
	// ReleaseAll: release every key/button injected so far.
	TReleaseAll
	// DragStart: controller -> controlled, right after Enter, when the user
	// carried an OS file drag across the edge. XferID names the netlink
	// stream that delivers the files (purpose "drag"). The left button is
	// considered held on the controlled side from now on.
	TDragStart
	// XferCancel: either direction. "Abort transfer XferID" (user cancelled,
	// size limit, error). Text may carry a human-readable reason.
	TXferCancel
)

func (t Type) String() string {
	names := [...]string{"?", "Hello", "Enter", "Leave", "MouseMove", "Button", "Scroll", "Key", "Clipboard", "ReleaseAll", "DragStart", "XferCancel"}
	if int(t) < len(names) {
		return names[t]
	}
	return fmt.Sprintf("Type(%d)", t)
}

// Message is a flat union; only the fields relevant to Type are encoded.
type Message struct {
	Type Type

	Version  uint16
	Name     string
	OS       string
	PeerSide Side
	ScreenH  float64
	Displays []Rect  // Hello: the sender's displays; empty from older versions
	Layout   *Layout // Hello: the sender's arrangement, from its point of view
	Pinned   bool    // Hello: PeerSide was forced for this run and overrides any Layout

	Frac   float64
	DX, DY float64
	Button uint8
	Down   bool
	HID    uint16
	Text   string // Clipboard: plain text; XferCancel: reason

	// Clipboard (inline rich formats; total of Text+HTML+RTF <= MaxText).
	HTML string
	RTF  []byte

	// DragStart / XferCancel.
	XferID uint64
}

var ErrShort = errors.New("proto: truncated message")

func Marshal(m Message) []byte {
	b := make([]byte, 0, 16)
	b = append(b, byte(m.Type))
	switch m.Type {
	case THello:
		b = binary.LittleEndian.AppendUint16(b, m.Version)
		b = appendStr(b, m.Name)
		b = appendStr(b, m.OS)
		b = append(b, byte(m.PeerSide))
		b = binary.LittleEndian.AppendUint64(b, math.Float64bits(m.ScreenH))
		b = appendScreens(b, m)
	case TEnter, TLeave:
		b = binary.LittleEndian.AppendUint64(b, math.Float64bits(m.Frac))
	case TMouseMove, TScroll:
		b = binary.LittleEndian.AppendUint32(b, math.Float32bits(float32(m.DX)))
		b = binary.LittleEndian.AppendUint32(b, math.Float32bits(float32(m.DY)))
	case TButton:
		b = append(b, m.Button, boolByte(m.Down))
	case TKey:
		b = binary.LittleEndian.AppendUint16(b, m.HID)
		b = append(b, boolByte(m.Down))
	case TClipboard:
		b = appendStr(b, m.Text)
		b = appendStr(b, m.HTML)
		b = appendStr(b, string(m.RTF))
	case TReleaseAll:
	case TDragStart:
		b = binary.LittleEndian.AppendUint64(b, m.XferID)
	case TXferCancel:
		b = binary.LittleEndian.AppendUint64(b, m.XferID)
		b = appendStr(b, m.Text)
	}
	return b
}

func Unmarshal(b []byte) (Message, error) {
	var m Message
	if len(b) < 1 {
		return m, ErrShort
	}
	m.Type = Type(b[0])
	r := reader{b: b[1:]}
	switch m.Type {
	case THello:
		m.Version = r.u16()
		m.Name = r.str()
		m.OS = r.str()
		m.PeerSide = Side(r.u8())
		m.ScreenH = math.Float64frombits(r.u64())
		r.screens(&m)
	case TEnter, TLeave:
		m.Frac = math.Float64frombits(r.u64())
	case TMouseMove, TScroll:
		m.DX = float64(math.Float32frombits(r.u32()))
		m.DY = float64(math.Float32frombits(r.u32()))
	case TButton:
		m.Button = r.u8()
		m.Down = r.u8() != 0
	case TKey:
		m.HID = r.u16()
		m.Down = r.u8() != 0
	case TClipboard:
		m.Text = r.str()
		m.HTML = r.str()
		if rtf := r.str(); rtf != "" {
			m.RTF = []byte(rtf)
		}
	case TReleaseAll:
	case TDragStart:
		m.XferID = r.u64()
	case TXferCancel:
		m.XferID = r.u64()
		m.Text = r.str()
	default:
		return m, fmt.Errorf("proto: unknown message type %d", b[0])
	}
	if r.err != nil {
		return m, r.err
	}
	if isNaNorInf(m.Frac) || isNaNorInf(m.DX) || isNaNorInf(m.DY) || isNaNorInf(m.ScreenH) {
		return m, errors.New("proto: non-finite number")
	}
	return m, nil
}

func isNaNorInf(f float64) bool { return math.IsNaN(f) || math.IsInf(f, 0) }

func boolByte(v bool) byte {
	if v {
		return 1
	}
	return 0
}

func appendStr(b []byte, s string) []byte {
	if len(s) > MaxText {
		s = s[:MaxText]
	}
	b = binary.LittleEndian.AppendUint32(b, uint32(len(s)))
	return append(b, s...)
}

type reader struct {
	b   []byte
	err error
}

func (r *reader) take(n int) []byte {
	if r.err != nil {
		return nil
	}
	if len(r.b) < n {
		r.err = ErrShort
		return nil
	}
	v := r.b[:n]
	r.b = r.b[n:]
	return v
}

func (r *reader) u8() uint8 {
	if v := r.take(1); v != nil {
		return v[0]
	}
	return 0
}
func (r *reader) u16() uint16 {
	if v := r.take(2); v != nil {
		return binary.LittleEndian.Uint16(v)
	}
	return 0
}
func (r *reader) u32() uint32 {
	if v := r.take(4); v != nil {
		return binary.LittleEndian.Uint32(v)
	}
	return 0
}
func (r *reader) u64() uint64 {
	if v := r.take(8); v != nil {
		return binary.LittleEndian.Uint64(v)
	}
	return 0
}
func (r *reader) str() string {
	n := r.u32()
	if r.err != nil {
		return ""
	}
	if n > MaxText {
		r.err = errors.New("proto: string too long")
		return ""
	}
	return string(r.take(int(n)))
}
