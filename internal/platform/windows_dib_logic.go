package platform

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/png"
	"math/bits"
)

func winImageSize(w, h int64) bool {
	return w > 0 && h > 0 && w <= winClipMaxBytes/4 && h <= winClipMaxBytes/(4*w)
}

// winDIBToPNG reads a packed DIB, without the BMP file header. BI_RGB uses
// BGR/BGRA; BI_BITFIELDS uses contiguous, disjoint masks. An all-zero alpha
// channel is the legacy GDI convention for an opaque bitmap.
func winDIBToPNG(b []byte) ([]byte, error) {
	bad := errors.New("platform: malformed or unsupported DIB")
	if len(b) < 40 || len(b) > winClipMaxBytes {
		return nil, bad
	}
	u32 := func(off int) uint32 { return binary.LittleEndian.Uint32(b[off:]) }
	header := int64(u32(0))
	switch header {
	case 40, 52, 56, 108, 124:
	default:
		return nil, bad
	}
	if header > int64(len(b)) || binary.LittleEndian.Uint16(b[12:]) != 1 {
		return nil, bad
	}
	w, signedH := int64(int32(u32(4))), int64(int32(u32(8)))
	h := signedH
	if h < 0 {
		h = -h
	}
	if !winImageSize(w, h) {
		return nil, bad
	}
	bpp, compression := binary.LittleEndian.Uint16(b[14:]), u32(16)
	if (bpp != 24 && bpp != 32) || (compression != 0 && !(compression == 3 && bpp == 32)) {
		return nil, bad
	}
	off := header
	masks := [4]uint32{0x00ff0000, 0x0000ff00, 0x000000ff, 0xff000000}
	if compression == 3 {
		if header == 40 {
			if len(b) < 52 {
				return nil, bad
			}
			off += 12 // BITMAPINFOHEADER stores three masks after the header
		}
		masks = [4]uint32{u32(40), u32(44), u32(48), 0}
		if header >= 56 {
			masks[3] = u32(52)
		}
		var used uint32
		for i, mask := range masks {
			if mask == 0 {
				if i < 3 {
					return nil, bad
				}
				continue
			}
			v := mask >> bits.TrailingZeros32(mask)
			if v&(v+1) != 0 || used&mask != 0 {
				return nil, bad
			}
			used |= mask
		}
	}
	// True-color DIBs may still carry an optimization color table.
	off += int64(u32(32)) * 4
	stride := ((w*int64(bpp) + 31) / 32) * 4
	if off > int64(len(b)) || stride*h > int64(len(b))-off {
		return nil, bad
	}
	// A packed clipboard DIBV5 places profile data after the pixels. It is
	// not part of the pixel offset; reject profiles overlapping pixels.
	if header == 124 && (u32(56) == 0x4c494e4b || u32(56) == 0x4d424544) {
		profile, size := int64(u32(112)), int64(u32(116))
		if size != 0 && (profile < off+stride*h || profile > int64(len(b)) || size > int64(len(b))-profile) {
			return nil, bad
		}
	}
	im := image.NewNRGBA(image.Rect(0, 0, int(w), int(h)))
	anyAlpha := false
	channel := func(pixel, mask uint32) uint8 {
		if mask == 0 {
			return 0
		}
		shift := bits.TrailingZeros32(mask)
		max := uint64(mask >> shift)
		return uint8((uint64((pixel&mask)>>shift)*255 + max/2) / max)
	}
	for y := int64(0); y < h; y++ {
		srcY := y
		if signedH > 0 {
			srcY = h - 1 - y
		}
		row := b[off+srcY*stride : off+(srcY+1)*stride]
		for x := int64(0); x < w; x++ {
			p := row[x*int64(bpp/8):]
			c := color.NRGBA{R: p[2], G: p[1], B: p[0], A: 255}
			if bpp == 32 {
				pixel := binary.LittleEndian.Uint32(p)
				c = color.NRGBA{R: channel(pixel, masks[0]), G: channel(pixel, masks[1]), B: channel(pixel, masks[2]), A: channel(pixel, masks[3])}
				anyAlpha = anyAlpha || pixel&masks[3] != 0
			}
			im.SetNRGBA(int(x), int(y), c)
		}
	}
	if bpp == 32 && !anyAlpha {
		for i := 3; i < len(im.Pix); i += 4 {
			im.Pix[i] = 255
		}
	}
	var out bytes.Buffer
	if err := png.Encode(&out, im); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// winPNGToDIB emits a bottom-up 32-bit BI_RGB DIB for older clipboard readers.
// The registered PNG representation preserves transparent pixels exactly.
func winPNGToDIB(b []byte) ([]byte, error) {
	if len(b) > winClipMaxBytes {
		return nil, errors.New("platform: PNG clipboard too large")
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	if !winImageSize(int64(cfg.Width), int64(cfg.Height)) || int64(cfg.Width)*int64(cfg.Height)*4 > winClipMaxBytes-40 {
		return nil, errors.New("platform: PNG dimensions too large")
	}
	im, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	w, h := cfg.Width, cfg.Height
	out := make([]byte, 40+4*w*h)
	binary.LittleEndian.PutUint32(out, 40)
	binary.LittleEndian.PutUint32(out[4:], uint32(w))
	binary.LittleEndian.PutUint32(out[8:], uint32(h))
	binary.LittleEndian.PutUint16(out[12:], 1)
	binary.LittleEndian.PutUint16(out[14:], 32)
	binary.LittleEndian.PutUint32(out[20:], uint32(4*w*h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color.NRGBAModel.Convert(im.At(x, y)).(color.NRGBA)
			i := 40 + ((h-1-y)*w+x)*4
			out[i], out[i+1], out[i+2], out[i+3] = c.B, c.G, c.R, c.A
		}
	}
	return out, nil
}
