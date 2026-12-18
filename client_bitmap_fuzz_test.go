package rdp

import (
	"testing"

	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
)

// FuzzBitmapRects draws one bitmap rectangle on a 6×5 screen. Pixels
// outside its destination keep their color, and an update covers the
// destination with whole rows of the depth it reports.
func FuzzBitmapRects(f *testing.F) {
	f.Add(uint16(1), uint16(1), uint16(3), uint16(2), uint16(4), uint16(2), uint16(16), uint16(0), uncompressedBitmap(16, 4, 2, false))
	f.Add(uint16(0), uint16(3), uint16(2), uint16(4), uint16(3), uint16(2), uint16(24), uint16(0), uncompressedBitmap(24, 3, 2, true))
	f.Add(uint16(5), uint16(4), uint16(6), uint16(4), uint16(2), uint16(1), uint16(32), uint16(1),
		[]byte{0x30, 0x20, 0xaa, 0xbb, 0x20, 0xcc, 0xdd, 0x20, 0xee, 0xff})
	f.Add(uint16(2), uint16(0), uint16(5), uint16(0), uint16(4), uint16(1), uint16(8), uint16(1), []byte{0, 0, 2, 0, 4, 0, 4, 0, 0x64, 7})
	f.Fuzz(func(t *testing.T, left, top, right, bottom, w, h, bpp, flags uint16, data []byte) {
		if w > 64 || h > 64 {
			return
		}
		fx := newBitmapFixture(t)
		fx.c.framebuf.Resize(6, 5)
		for y := range 5 {
			for x := range 6 {
				c := startColor(x, y)
				copy(fx.c.framebuf.image().row(x, y, 1), c[:])
			}
		}
		fx.c.processBitmapRects([]pdu.BitmapData{{
			DestLeft: left, DestTop: top, DestRight: right, DestBottom: bottom,
			Width: w, Height: h, BitsPerPixel: bpp, Flags: flags, Data: data,
		}})
		cx := min(int(right)-int(left)+1, int(w))
		cy := min(int(bottom)-int(top)+1, int(h))
		for y := range 5 {
			for x := range 6 {
				c := startColor(x, y)
				if !inRect(x, y, int(left), int(top), cx, cy) && fx.pixel(x, y) != [4]byte{c[0], c[1], c[2], 0xff} {
					t.Fatalf("pixel (%d,%d) outside the destination changed", x, y)
				}
			}
		}
		checkBitmapUpdate(t, fx.updates, int(left), int(top), cx, cy)
	})
}

// checkBitmapUpdate allows no update or one for the destination whose
// data holds whole rows at its reported depth. Updates read back from
// the framebuffer are clipped to the 6×5 screen.
func checkBitmapUpdate(t *testing.T, updates []BitmapUpdate, left, top, cx, cy int) {
	t.Helper()
	if len(updates) == 0 {
		return
	}
	u := updates[0]
	if len(updates) > 1 || u.Width <= 0 || u.Height <= 0 {
		t.Fatalf("updates = %d, first %dx%d", len(updates), u.Width, u.Height)
	}
	if u.X < left || u.Y < top || u.X+u.Width > left+cx || u.Y+u.Height > top+cy {
		t.Fatalf("update %d,%d %dx%d outside %d,%d %dx%d", u.X, u.Y, u.Width, u.Height, left, top, cx, cy)
	}
	if len(u.Data) != u.Width*u.Height*bppToBytes(u.BitsPerPixel) {
		t.Fatalf("update holds %d bytes for %dx%d at %d bpp", len(u.Data), u.Width, u.Height, u.BitsPerPixel)
	}
}
