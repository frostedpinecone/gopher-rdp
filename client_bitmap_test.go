package rdp

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
)

// bitmapPixel is one test pixel: its bytes on the wire and the color the
// framebuffer must show for it.
type bitmapPixel struct {
	wire  []byte
	color rgb
}

// depthPixel encodes a distinct pixel for top-down position (x, y) at a
// color depth, for x below 4. Palette indices use colors that
// newBitmapFixture sets.
func depthPixel(bpp, x, y int) bitmapPixel {
	v := x*16 + y + 1
	switch bpp {
	case 32, 24:
		c := rgb{byte(0x40 + v), byte(0x80 + v), byte(0xc0 - v)}
		wire := []byte{c[2], c[1], c[0]}
		if bpp == 32 {
			wire = append(wire, 0x00)
		}
		return bitmapPixel{wire, c}
	case 16:
		r, g, b := (v*3)&31, v&63, (31-v)&31
		return bitmapPixel{binary.LittleEndian.AppendUint16(nil, uint16(r<<11|g<<5|b)),
			rgb{byte(r<<3 | r>>2), byte(g<<2 | g>>4), byte(b<<3 | b>>2)}}
	case 15:
		r, g, b := v&31, v>>5<<4|(v*5)&15, (v*3)&31
		return bitmapPixel{binary.LittleEndian.AppendUint16(nil, uint16(r<<10|g<<5|b)),
			rgb{byte(r<<3 | r>>2), byte(g<<3 | g>>2), byte(b<<3 | b>>2)}}
	default:
		return bitmapPixel{[]byte{byte(v)}, paletteColor(v)}
	}
}

// paletteColor is the session palette entry for an index.
func paletteColor(i int) rgb { return rgb{byte(i * 5), byte(i * 7), byte(255 - i)} }

// uncompressedBitmap encodes a w×h image from the bottom row up. Padded
// rows end with 0xee bytes up to a multiple of four.
func uncompressedBitmap(bpp, w, h int, padded bool) []byte {
	var data []byte
	for y := h - 1; y >= 0; y-- {
		start := len(data)
		for x := range w {
			data = append(data, depthPixel(bpp, x, y).wire...)
		}
		for padded && (len(data)-start)%4 != 0 {
			data = append(data, 0xee)
		}
	}
	return data
}

// bitmapCase is one uncompressed bitmap drawn at (left, top) with a
// destination of dw×dh pixels.
type bitmapCase struct {
	name              string
	bpp, w, h         int
	padded            bool
	left, top, dw, dh int
	wider             bool // the order's destination extends one pixel further
}

// TestUncompressedBitmaps checks that uncompressed rows arrive bottom-up
// with packed or four-byte rows, and that the destination shows the
// image's top-left part (MS-RDPBCGR 2.2.9.1.1.3.1.2.2).
func TestUncompressedBitmaps(t *testing.T) {
	for _, bc := range []bitmapCase{
		{name: "32 bpp", bpp: 32, w: 2, h: 2, left: 1, top: 1, dw: 2, dh: 2},
		{name: "24 bpp padded", bpp: 24, w: 3, h: 2, padded: true, left: 0, top: 1, dw: 3, dh: 2},
		{name: "24 bpp packed", bpp: 24, w: 3, h: 2, left: 1, top: 0, dw: 3, dh: 2},
		{name: "16 bpp cropped", bpp: 16, w: 4, h: 3, left: 1, top: 0, dw: 3, dh: 2},
		{name: "15 bpp", bpp: 15, w: 2, h: 3, left: 2, top: 1, dw: 2, dh: 3},
		{name: "8 bpp padded", bpp: 8, w: 3, h: 2, padded: true, left: 1, top: 2, dw: 3, dh: 2},
		{name: "destination wider than the bitmap", bpp: 16, w: 2, h: 2, left: 0, top: 0, dw: 2, dh: 2, wider: true},
	} {
		t.Run(bc.name, func(t *testing.T) { checkUncompressedBitmap(t, &bc) })
	}
}

// checkUncompressedBitmap draws one case on a 4×4 screen and compares
// every pixel and the update with the image's top-left part.
func checkUncompressedBitmap(t *testing.T, bc *bitmapCase) {
	t.Helper()
	f := newBitmapFixture(t)
	f.c.processBitmapRects([]pdu.BitmapData{{
		DestLeft: uint16(bc.left), DestTop: uint16(bc.top),
		DestRight: uint16(bc.left + bc.dw - 1 + boolInt(bc.wider)), DestBottom: uint16(bc.top + bc.dh - 1),
		Width: uint16(bc.w), Height: uint16(bc.h), BitsPerPixel: uint16(bc.bpp),
		Data: uncompressedBitmap(bc.bpp, bc.w, bc.h, bc.padded),
	}})
	f.expect(func(x, y int, old rgb) rgb {
		if inRect(x, y, bc.left, bc.top, bc.dw, bc.dh) {
			return depthPixel(bc.bpp, x-bc.left, y-bc.top).color
		}
		return old
	})
	if bc.bpp == 8 {
		f.expectUpdate([4]int{bc.left, bc.top, bc.dw, bc.dh})
		return
	}
	var want []byte
	for y := bc.dh - 1; y >= 0; y-- {
		for x := range bc.dw {
			p := depthPixel(bc.bpp, x, y)
			if bc.bpp == 32 {
				want = append(want, p.color[0], p.color[1], p.color[2], 0xff)
			} else {
				want = append(want, p.wire...)
			}
		}
	}
	if len(f.updates) != 1 {
		t.Fatalf("%d updates, want 1", len(f.updates))
	}
	u := f.updates[0]
	if u.X != bc.left || u.Y != bc.top || u.Width != bc.dw || u.Height != bc.dh || u.BitsPerPixel != bc.bpp {
		t.Fatalf("update %d,%d %dx%d at %d bpp", u.X, u.Y, u.Width, u.Height, u.BitsPerPixel)
	}
	if !bytes.Equal(u.Data, want) {
		t.Fatalf("update data = %x, want %x", u.Data, want)
	}
}

// boolInt returns 1 for true.
func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// newBitmapFixture returns a 4×4 drawing fixture with a session palette.
func newBitmapFixture(t *testing.T) *drawFixture {
	t.Helper()
	f := newDrawFixture(t, 4, 4)
	f.c.logFp = discardLogger
	for i := range 256 {
		f.c.framebuf.Palette[i] = paletteColor(i)
	}
	return f
}

// TestBitmapLengthMismatch drops uncompressed bitmaps whose length fits
// neither packed nor padded rows, and an unsupported depth.
func TestBitmapLengthMismatch(t *testing.T) {
	packed := uncompressedBitmap(16, 3, 2, false)
	for _, tc := range []struct {
		name string
		bpp  uint16
		data []byte
	}{
		{"between packed and padded", 16, append(packed, 0xee, 0xee)},
		{"short", 16, packed[:len(packed)-1]},
		{"unsupported depth", 12, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBitmapFixture(t)
			f.c.processBitmapRects([]pdu.BitmapData{{
				DestRight: 2, DestBottom: 1, Width: 3, Height: 2, BitsPerPixel: tc.bpp, Data: tc.data,
			}})
			f.expect(unchanged)
			f.expectUpdate([4]int{})
		})
	}
}

// TestCompressedBitmaps checks interleaved RLE with and without its
// compression header, and RDP 6.0 planar data at 32 bpp.
func TestCompressedBitmaps(t *testing.T) {
	// A run of four pixels of palette index 7, after a TS_CD_HEADER
	// that declares two compressed bytes. A run after them is ignored.
	run := []byte{0x64, 7}
	header := []byte{0, 0, 2, 0, 4, 0, 4, 0}
	// Without a header, five runs of four cover a 20-pixel row.
	runs := []byte{0x64, 7, 0x64, 8, 0x64, 9, 0x64, 10, 0x64, 11}
	planar := []byte{0x30, 0x20, 0xaa, 0xbb, 0x20, 0xcc, 0xdd, 0x20, 0xee, 0xff}
	for _, tc := range []struct {
		name     string
		bpp      int
		w, width int // destination and bitmap widths
		flags    uint16
		data     []byte
		want     func(x int) rgb
	}{
		{"RLE with header", 8, 4, 4, pdu.BitmapCompression, append(append([]byte{}, header...), run[0], run[1], 0x64, 8),
			func(int) rgb { return paletteColor(7) }},
		{"RLE without header", 8, 4, 20, pdu.BitmapCompression | pdu.NoBitmapCompressionHdr, runs,
			func(int) rgb { return paletteColor(7) }},
		{"planar", 32, 2, 2, pdu.BitmapCompression, planar, func(x int) rgb {
			return [2]rgb{{0xaa, 0xcc, 0xee}, {0xbb, 0xdd, 0xff}}[x]
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBitmapFixture(t)
			w, width := tc.w, tc.width
			f.c.processBitmapRects([]pdu.BitmapData{{
				DestTop: 3, DestRight: uint16(w - 1), DestBottom: 3, Width: uint16(width), Height: 1,
				BitsPerPixel: uint16(tc.bpp), Flags: tc.flags, Data: tc.data,
			}})
			f.expect(func(x, y int, old rgb) rgb {
				if y == 3 && x < w {
					return tc.want(x)
				}
				return old
			})
			if len(f.updates) != 1 || f.updates[0].Width != w {
				t.Fatalf("updates = %+v", f.updates)
			}
		})
	}
}

// BenchmarkBitmapRects draws one uncompressed 64×64 tile per depth on
// a 256×256 screen, as Windows sends bitmap updates.
func BenchmarkBitmapRects(b *testing.B) {
	for _, bpp := range []int{32, 24, 16, 8} {
		b.Run(fmt.Sprintf("%dbpp", bpp), func(b *testing.B) {
			f := newDrawFixture(b, 256, 256)
			f.c.logFp = discardLogger
			f.c.OnBitmap(func(*BitmapUpdate) {})
			data := bytes.Repeat(depthPixel(bpp, 1, 1).wire, 64*64)
			rects := []pdu.BitmapData{{
				DestLeft: 64, DestTop: 64, DestRight: 127, DestBottom: 127,
				Width: 64, Height: 64, BitsPerPixel: uint16(bpp), Data: data,
			}}
			b.ReportAllocs()
			for b.Loop() {
				f.c.processBitmapRects(rects)
			}
		})
	}
}
