package orders

import (
	"bytes"
	"slices"
	"testing"
)

// TestPolygonBrush checks signed deltas, screen-relative brush origins
// and clipping with a shared left edge one pixel off the screen.
func TestPolygonBrush(t *testing.T) {
	points := [256]byte{0x64, 3, 2, 0x7d} // right 3, down 2, left 3
	s := PolygonSCState{X: -1, Rop2: 13, Color: 0x030201, NumDeltaEntries: 3, VarLen: 4, VarBytes: points}
	fb := make([]byte, 4*3*4)
	x, y, w, h, buf := DrawPolygonSC(fb, 4, 3, &s, make([]int, 0, 6), 24, nil)
	if x != -1 || y != 0 || w != 4 || h != 3 || !slices.Equal(buf, []int{3, 0, 0, 2, -3, 0}) {
		t.Fatalf("polygon = %d,%d %dx%d deltas %v", x, y, w, h, buf)
	}
	row := slices.Concat(bytes.Repeat([]byte{1, 2, 3, 255}, 3), make([]byte, 4))
	if !bytes.Equal(fb, slices.Concat(make([]byte, 16), row, row)) {
		t.Fatalf("solid polygon = %x", fb)
	}
	clear(fb)
	b := PolygonCBState{X: -1, NumDeltaEntries: 3, VarLen: 4, VarBytes: points}
	_, _, _, _, next := DrawPolygonCB(fb, 4, 3, &b, buf, 24, [8]byte{0x80}, [256]byte{}, false, 1, 2, 3, 4, 5, 6, 1, 1, 13)
	patterned := bytes.Clone(row)
	copy(patterned[4:], []byte{4, 5, 6, 255})
	if !bytes.Equal(fb, slices.Concat(make([]byte, 16), patterned, row)) || &next[0] != &buf[0] {
		t.Fatalf("patterned polygon = %x, deltas %v", fb, next)
	}
}

// TestPointBoundaries checks that an incomplete coordinate never draws
// an edge and that flag bits restart after four points.
func TestPointBoundaries(t *testing.T) {
	data := []byte{0xff, 0x40, 0x81, 1}
	var dst [10]int
	if !decodeDeltaPoints(data, dst[:]) || dst != [10]int{8: 257} {
		t.Fatalf("second flag byte = %v", dst)
	}
	for _, bad := range [][]byte{data[:1], data[:2], data[:3], {0xff, 0x40, 0x81, 1, 0}} {
		if decodeDeltaPoints(bad, dst[:]) {
			t.Fatalf("accepted point list %x", bad)
		}
	}
	s := PolygonSCState{Rop2: 13, Color: 255, NumDeltaEntries: 3, VarLen: 4, VarBytes: [256]byte{0x64, 2, 2, 0x80}}
	fb := bytes.Repeat([]byte{7}, 3*3*4)
	before := bytes.Clone(fb)
	_, _, w, h, _ := DrawPolygonSC(fb, 3, 3, &s, nil, 24, nil)
	if w != 0 || h != 0 || !bytes.Equal(fb, before) {
		t.Fatalf("truncated polygon produced %dx%d, pixels %x", w, h, fb)
	}
}

// TestEllipsePixels verifies both axes of an XOR outline and the brush
// origin of a filled ellipse in the same inclusive rectangle.
func TestEllipsePixels(t *testing.T) {
	s := EllipseSCState{Left: 1, Top: 1, Right: 7, Bottom: 5, Color: 0x030201, Rop2: 7}
	fb := make([]byte, 9*7*4)
	DrawEllipseSC(fb, 9, 7, &s, 24, nil)
	for _, pt := range [][2]int{{4, 1}, {4, 5}, {1, 3}, {7, 3}} {
		off := ((6-pt[1])*9 + pt[0]) * 4
		if !bytes.Equal(fb[off:off+3], []byte{1, 2, 3}) {
			t.Fatalf("missing outline point %v", pt)
		}
	}
	if fb[(3*9+4)*4] != 0 || fb[(5*9+1)*4] != 0 {
		t.Fatal("outline filled the center or a corner")
	}
	clear(fb)
	b := EllipseCBState{Left: 1, Top: 1, Right: 7, Bottom: 5, FillMode: 1}
	var tile [256]byte
	copy(tile[32+4:], []byte{7, 8, 9, 10})
	x, y, w, h := DrawEllipseCB(fb, 9, 7, &b, 24, [8]byte{}, tile, true, 1, 2, 3, 4, 5, 6, 3, 2, 13)
	off := (3*9 + 4) * 4
	if x != 1 || y != 1 || w != 7 || h != 5 || !bytes.Equal(fb[off:off+4], []byte{7, 8, 9, 255}) {
		t.Fatalf("brush ellipse = %d,%d %dx%d, center %x", x, y, w, h, fb[off:off+4])
	}
}

// TestDesktopSaveRows checks pixel offsets, bottom-up rows and cache
// stride when only the right column of a saved area is on screen.
func TestDesktopSaveRows(t *testing.T) {
	var dc DesktopSaveCache
	fb := []byte{3, 0, 0, 255, 4, 0, 0, 255, 1, 0, 0, 255, 2, 0, 0, 255}
	dc.Save(230396, 0, 0, 1, 1, fb, 2, 2)
	if !bytes.Equal(dc.data[230396*4:], []byte{1, 0, 0, 255, 2, 0, 0, 255, 3, 0, 0, 255, 4, 0, 0, 255}) {
		t.Fatal("last four saved pixels are out of order")
	}
	clear(fb)
	x, y, w, h := dc.Restore(230396, -1, 0, 0, 1, fb, 2, 2)
	if x != 0 || y != 0 || w != 1 || h != 2 || !bytes.Equal(fb, []byte{4, 0, 0, 255, 0, 0, 0, 0, 2, 0, 0, 255, 0, 0, 0, 0}) {
		t.Fatalf("clipped restore = %d,%d %dx%d %x", x, y, w, h, fb)
	}
	dc.Save(230396, -1, 0, 0, 1, []byte{6, 0, 0, 255, 5, 0, 0, 255}, 1, 2)
	if !bytes.Equal(dc.data[230396*4:], []byte{1, 0, 0, 255, 5, 0, 0, 255, 3, 0, 0, 255, 6, 0, 0, 255}) {
		t.Fatal("clipped save changed cache stride")
	}
}

// TestDesktopSaveLimits rejects wrapped offsets and oversized rectangles
// before touching either the cache or the destination.
func TestDesktopSaveLimits(t *testing.T) {
	var dc DesktopSaveCache
	dc.data[0], dc.data[len(dc.data)-4] = 1, 2
	fb := bytes.Repeat([]byte{7}, 16)
	for _, tc := range []struct {
		offset        uint32
		right, bottom int
	}{
		{230399, 1, 0}, {1 << 30, 0, 0}, {0xffffffff, 0, 0}, {0, 32767, 32767},
	} {
		dc.Save(tc.offset, 0, 0, tc.right, tc.bottom, fb, 2, 2)
		_, _, w, h := dc.Restore(tc.offset, 0, 0, tc.right, tc.bottom, fb, 2, 2)
		if w != 0 || h != 0 || dc.data[0] != 1 || dc.data[len(dc.data)-4] != 2 || !bytes.Equal(fb, bytes.Repeat([]byte{7}, 16)) {
			t.Fatalf("invalid desktop save %+v changed state", tc)
		}
	}
}
