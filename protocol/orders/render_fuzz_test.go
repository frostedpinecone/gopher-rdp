package orders

import (
	"bytes"
	"testing"
)

// FuzzRenderOrders compares transparent tiles and direct draws on a
// blank screen. Independent caches keep one path from supplying a
// missing glyph or fragment to the other.
func FuzzRenderOrders(f *testing.F) {
	f.Add([]byte{7, 0, 0xff, 3, 2, 0xfe, 3, 2}, byte(0))
	f.Add([]byte{7, 0x80, 2}, byte(0))
	f.Add([]byte{7, 0x41, 0x42, 3, 2, 0xa0, 0x40, 0, 0, 65, 0}, byte(1))
	f.Add([]byte{0x64, 3, 2, 0x7d}, byte(2))
	f.Fuzz(func(t *testing.T, data []byte, mode byte) {
		if len(data) > 255 {
			return
		}
		if mode%3 == 2 {
			checkPointList(t, data)
			return
		}
		var a, b GlyphCache
		g := CachedGlyph{CX: 2, CY: 1, Data: []byte{0xc0}}
		a.Set(0, 7, &g)
		b.Set(0, 7, &g)
		fb := make([]byte, 8*8*4)
		var pixels []byte
		if mode%3 == 0 {
			s := GlyphIndexState{BkRight: 8, BkBottom: 8, BackColor: 5, FlAccel: mode, VarLen: byte(len(data))}
			copy(s.VarBytes[:], data)
			pixels, _, _, _, _, _ = RenderGlyphIndex(nil, &s, &a, 24, nil)
			RenderGlyphIndexFB(fb, 8, 8, &s, &b, 24, nil)
		} else {
			s := FastIndexState{BkRight: 8, BkBottom: 8, BackColor: 5, X: 1, Y: 2, VarLen: byte(len(data))}
			copy(s.VarBytes[:], data)
			pixels, _, _, _, _, _ = RenderFastGlyph(nil, &s, &a, 24, nil)
			RenderFastGlyphFB(fb, 8, 8, &s, &b, 24, nil)
			if pixels == nil {
				pixels = make([]byte, len(fb))
			}
		}
		if !bytes.Equal(pixels, fb) {
			t.Fatal("tile and framebuffer disagree")
		}
	})
}

// checkPointList verifies that the final byte belongs to the last
// coordinate or flag. A proper prefix cannot describe the same list.
func checkPointList(t *testing.T, data []byte) {
	t.Helper()
	var points [6]int
	if decodeDeltaPoints(data, points[:]) && decodeDeltaPoints(data[:len(data)-1], points[:]) {
		t.Fatal("point decoder accepted an incomplete list")
	}
}
