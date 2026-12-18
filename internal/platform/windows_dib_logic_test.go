package platform

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"testing"
)

func winTestPNG(t *testing.T, im image.Image) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, im); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func winTestDIB(t *testing.T, b []byte) image.Image {
	t.Helper()
	p, err := winDIBToPNG(b)
	if err != nil {
		t.Fatal(err)
	}
	im, err := png.Decode(bytes.NewReader(p))
	if err != nil {
		t.Fatal(err)
	}
	return im
}

func winTestPixel(t *testing.T, im image.Image, x, y int, want color.NRGBA) {
	t.Helper()
	got := color.NRGBAModel.Convert(im.At(x, y)).(color.NRGBA)
	if got != want {
		t.Fatalf("pixel(%d,%d)=%v, want %v", x, y, got, want)
	}
}

func TestDIBPNGRoundTrip(t *testing.T) {
	im := image.NewNRGBA(image.Rect(0, 0, 2, 2))
	colors := []color.NRGBA{{255, 0, 0, 255}, {0, 255, 0, 128}, {0, 0, 255, 255}, {0, 0, 0, 0}}
	for i, c := range colors {
		im.SetNRGBA(i%2, i/2, c)
	}
	dib, err := winPNGToDIB(winTestPNG(t, im))
	if err != nil {
		t.Fatal(err)
	}
	if len(dib) != 56 || int32(binary.LittleEndian.Uint32(dib[8:])) != 2 || dib[14] != 32 || dib[16] != 0 {
		t.Fatal("wrong bottom-up BI_RGB header")
	}
	if !bytes.Equal(dib[40:44], []byte{255, 0, 0, 255}) {
		t.Fatal("not bottom-up BGRA")
	}
	for i, c := range colors {
		winTestPixel(t, winTestDIB(t, dib), i%2, i/2, c)
	}
	// Same bitmap stored top-down must decode identically.
	top := bytes.Clone(dib)
	binary.LittleEndian.PutUint32(top[8:], ^uint32(1)) // -2
	copy(top[40:48], dib[48:56])
	copy(top[48:56], dib[40:48])
	for i, c := range colors {
		winTestPixel(t, winTestDIB(t, top), i%2, i/2, c)
	}
}

func TestDIB24AndAlpha(t *testing.T) {
	b := make([]byte, 48)
	binary.LittleEndian.PutUint32(b, 40)
	binary.LittleEndian.PutUint32(b[4:], 1)
	binary.LittleEndian.PutUint32(b[8:], 2)
	binary.LittleEndian.PutUint16(b[12:], 1)
	binary.LittleEndian.PutUint16(b[14:], 24)
	copy(b[40:], []byte{0, 0, 255, 99, 0, 255, 0, 99}) // DWORD padding must be ignored
	im := winTestDIB(t, b)
	winTestPixel(t, im, 0, 0, color.NRGBA{0, 255, 0, 255})
	winTestPixel(t, im, 0, 1, color.NRGBA{255, 0, 0, 255})
	binary.LittleEndian.PutUint16(b[14:], 32)
	b[43], b[47] = 0, 0
	im = winTestDIB(t, b)
	winTestPixel(t, im, 0, 0, color.NRGBA{0, 255, 0, 255})
	winTestPixel(t, im, 0, 1, color.NRGBA{255, 0, 0, 255})
	b[43] = 127
	im = winTestDIB(t, b)
	winTestPixel(t, im, 0, 1, color.NRGBA{255, 0, 0, 127})
	winTestPixel(t, im, 0, 0, color.NRGBA{0, 255, 0, 0})
}

func TestDIBBitfields(t *testing.T) {
	for _, header := range []int{40, 52, 56, 108, 124} {
		for _, top := range []bool{false, true} {
			off := header
			if off == 40 {
				off += 12
			}
			b := make([]byte, off+8)
			binary.LittleEndian.PutUint32(b, uint32(header))
			binary.LittleEndian.PutUint32(b[4:], 1)
			h := uint32(2)
			if top {
				h = ^uint32(1)
			}
			binary.LittleEndian.PutUint32(b[8:], h)
			binary.LittleEndian.PutUint16(b[12:], 1)
			binary.LittleEndian.PutUint16(b[14:], 32)
			binary.LittleEndian.PutUint32(b[16:], 3)
			// 10-bit RGB, reversed channel order, plus 2-bit alpha.
			binary.LittleEndian.PutUint32(b[40:], 0x3ff)
			binary.LittleEndian.PutUint32(b[44:], 0xffc00)
			binary.LittleEndian.PutUint32(b[48:], 0x3ff00000)
			if header >= 56 {
				binary.LittleEndian.PutUint32(b[52:], 0xc0000000)
			}
			binary.LittleEndian.PutUint32(b[off:], 0x800003ff)
			binary.LittleEndian.PutUint32(b[off+4:], 0xfff00000)
			a := uint8(255)
			if header >= 56 {
				a = 170
			}
			y := 1
			if top {
				y = 0
			}
			im := winTestDIB(t, b)
			winTestPixel(t, im, 0, y, color.NRGBA{255, 0, 0, a})
			winTestPixel(t, im, 0, 1-y, color.NRGBA{0, 0, 255, 255})
		}
	}
}

func TestDIBMalformed(t *testing.T) {
	im := image.NewNRGBA(image.Rect(0, 0, 1, 1))
	b, _ := winPNGToDIB(winTestPNG(t, im))
	for _, n := range []int{0, 1, 39, 40, 43} {
		if _, err := winDIBToPNG(b[:n]); err == nil {
			t.Fatalf("accepted %d bytes", n)
		}
	}
	for _, field := range []struct {
		off   int
		value uint32
	}{{0, 41}, {4, 0}, {4, 0xffffffff}, {4, 0x7fffffff}, {8, 0}, {8, 0x80000000}, {12, 0}, {14, 16}, {16, 1}, {32, 0xffffffff}} {
		bad := bytes.Clone(b)
		binary.LittleEndian.PutUint32(bad[field.off:], field.value)
		if _, err := winDIBToPNG(bad); err == nil {
			t.Fatalf("accepted field %d=%x", field.off, field.value)
		}
	}
	for _, masks := range [][3]uint32{{0, 0xff00, 0xff}, {0xff0000, 0xff0000, 0xff}, {0x550000, 0xff00, 0xff}} {
		bad := make([]byte, 56)
		copy(bad, b[:40])
		binary.LittleEndian.PutUint32(bad[16:], 3)
		for i, m := range masks {
			binary.LittleEndian.PutUint32(bad[40+4*i:], m)
		}
		if _, err := winDIBToPNG(bad); err == nil {
			t.Fatal("accepted invalid masks")
		}
	}
	if _, err := winPNGToDIB([]byte("bad PNG")); err == nil {
		t.Fatal("accepted bad PNG")
	}
	if winImageSize(1<<31, 1<<31) || winImageSize(-1, 4) || winImageSize(0, 1) {
		t.Fatal("unbounded image dimensions")
	}
}

func TestDIBNonzeroAlphaBelowEightBitPrecision(t *testing.T) {
	b := make([]byte, 60)
	binary.LittleEndian.PutUint32(b, 56)
	binary.LittleEndian.PutUint32(b[4:], 1)
	binary.LittleEndian.PutUint32(b[8:], 1)
	binary.LittleEndian.PutUint16(b[12:], 1)
	binary.LittleEndian.PutUint16(b[14:], 32)
	binary.LittleEndian.PutUint32(b[16:], 3)
	for i, mask := range []uint32{0x007f0000, 0x0000ff00, 0x000000ff, 0xff800000} {
		binary.LittleEndian.PutUint32(b[40+4*i:], mask)
	}
	// A nonzero 9-bit alpha value rounds to zero at PNG's 8-bit precision.
	// It must not trigger the legacy all-zero-alpha means opaque fallback.
	binary.LittleEndian.PutUint32(b[56:], 0x00ff0000)
	winTestPixel(t, winTestDIB(t, b), 0, 0, color.NRGBA{R: 255})
}

func TestDIBColorTableAndProfile(t *testing.T) {
	b := make([]byte, 124+4+4+8)
	binary.LittleEndian.PutUint32(b, 124)
	binary.LittleEndian.PutUint32(b[4:], 1)
	binary.LittleEndian.PutUint32(b[8:], 1)
	binary.LittleEndian.PutUint16(b[12:], 1)
	binary.LittleEndian.PutUint16(b[14:], 32)
	binary.LittleEndian.PutUint32(b[32:], 1)          // optimization color table
	binary.LittleEndian.PutUint32(b[56:], 0x4d424544) // PROFILE_EMBEDDED
	binary.LittleEndian.PutUint32(b[112:], 132)
	binary.LittleEndian.PutUint32(b[116:], 8)
	copy(b[128:], []byte{0, 0, 255, 255})
	winTestPixel(t, winTestDIB(t, b), 0, 0, color.NRGBA{255, 0, 0, 255})
	binary.LittleEndian.PutUint32(b[112:], 128)
	if _, err := winDIBToPNG(b); err == nil {
		t.Fatal("accepted profile overlapping pixels")
	}
	binary.LittleEndian.PutUint32(b[56:], 0) // profile fields are ignored without a profile color space
	winTestPixel(t, winTestDIB(t, b), 0, 0, color.NRGBA{255, 0, 0, 255})
}

func FuzzWinDIB(f *testing.F) {
	f.Add([]byte{})
	b := make([]byte, 44)
	binary.LittleEndian.PutUint32(b, 40)
	binary.LittleEndian.PutUint32(b[4:], 1)
	binary.LittleEndian.PutUint32(b[8:], 1)
	binary.LittleEndian.PutUint16(b[12:], 1)
	binary.LittleEndian.PutUint16(b[14:], 32)
	f.Add(b)
	f.Fuzz(func(t *testing.T, b []byte) {
		if len(b) < 1<<20 {
			_, _ = winDIBToPNG(b)
		}
	})
}
