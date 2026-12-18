package orders

import (
	"encoding/binary"
	"testing"
)

// TestBresenhamHorizontal checks a horizontal line.
func TestBresenhamHorizontal(t *testing.T) {
	w, h := 10, 5
	fb := make([]byte, w*h*4)
	s := &LineToState{
		StartX: 2, StartY: 2, EndX: 7, EndY: 2,
		PenColor: 0x0000FF, // red (wire: R in low byte)
		Rop2:     0x0D,     // COPYPEN
	}
	x, y, bw, bh := DrawLineTo(fb, w, h, s, 24, nil)
	if x != 2 || y != 2 || bw != 6 || bh != 1 {
		t.Errorf("bbox = (%d,%d,%d,%d), want (2,2,6,1)", x, y, bw, bh)
	}
	// Check pixel at (2,2) — bottom-up row = h-1-y = 2
	stride := w * 4
	for px := 2; px <= 7; px++ {
		off := (h-1-2)*stride + px*4
		if fb[off] != 0xFF || fb[off+1] != 0x00 || fb[off+2] != 0x00 {
			t.Errorf("pixel(%d,2) = RGBA(%d,%d,%d), want (255,0,0)",
				px, fb[off], fb[off+1], fb[off+2])
		}
	}
	// Check pixel outside the line is untouched
	off := (h-1-2)*stride + 1*4
	if fb[off] != 0 || fb[off+1] != 0 || fb[off+2] != 0 {
		t.Errorf("pixel(1,2) should be black, got RGBA(%d,%d,%d)", fb[off], fb[off+1], fb[off+2])
	}
}

// TestBresenhamVertical checks a vertical line.
func TestBresenhamVertical(t *testing.T) {
	w, h := 5, 10
	fb := make([]byte, w*h*4)
	s := &LineToState{
		StartX: 2, StartY: 1, EndX: 2, EndY: 8,
		PenColor: 0x00FF00, // green (wire: G in mid byte)
		Rop2:     0x0D,
	}
	_, _, bw, bh := DrawLineTo(fb, w, h, s, 24, nil)
	if bw != 1 || bh != 8 {
		t.Errorf("bbox size = (%d,%d), want (1,8)", bw, bh)
	}
	stride := w * 4
	for py := 1; py <= 8; py++ {
		off := (h-1-py)*stride + 2*4
		if fb[off+1] != 0xFF {
			t.Errorf("pixel(2,%d) G=%d, want 255", py, fb[off+1])
		}
	}
}

// TestBresenhamDiagonal checks a diagonal line.
func TestBresenhamDiagonal(t *testing.T) {
	w, h := 10, 10
	fb := make([]byte, w*h*4)
	s := &LineToState{
		StartX: 0, StartY: 0, EndX: 4, EndY: 4,
		PenColor: 0xFFFFFF,
		Rop2:     0x0D,
	}
	DrawLineTo(fb, w, h, s, 24, nil)
	stride := w * 4
	// Diagonal: each (i,i) from 0..4 should be set
	for i := 0; i <= 4; i++ {
		off := (h-1-i)*stride + i*4
		if fb[off] != 0xFF || fb[off+1] != 0xFF || fb[off+2] != 0xFF {
			t.Errorf("pixel(%d,%d) not white", i, i)
		}
	}
}

// TestBresenhamROP2XOR checks XOR against existing pixels.
func TestBresenhamROP2XOR(t *testing.T) {
	w, h := 5, 1
	fb := make([]byte, w*h*4)
	// Pre-fill pixel (2,0) with white
	fb[2*4] = 0xFF
	fb[2*4+1] = 0xFF
	fb[2*4+2] = 0xFF
	fb[2*4+3] = 0xFF

	s := &LineToState{
		StartX: 2, StartY: 0, EndX: 2, EndY: 0,
		PenColor: 0x0000FF, // red (wire: R in low byte)
		Rop2:     0x07,     // R2_XORPEN
	}
	DrawLineTo(fb, w, h, s, 24, nil)
	// White XOR Red(R=FF,G=0,B=0) → R=FF^FF=00, G=FF^00=FF, B=FF^00=FF
	off := 2 * 4
	if fb[off] != 0x00 || fb[off+1] != 0xFF || fb[off+2] != 0xFF {
		t.Errorf("XOR result RGBA(%d,%d,%d), want (0,255,255)", fb[off], fb[off+1], fb[off+2])
	}
}

// TestApplyROP3 checks ternary raster operations.
func TestApplyROP3(t *testing.T) {
	tests := []struct {
		name          string
		rop           byte
		pat, src, dst byte
		want          byte
	}{
		{"SRCCOPY", 0xCC, 0x00, 0xAB, 0x55, 0xAB},
		{"BLACKNESS", 0x00, 0xFF, 0xFF, 0xFF, 0x00},
		{"WHITENESS", 0xFF, 0x00, 0x00, 0x00, 0xFF},
		{"SRCPAINT", 0xEE, 0x00, 0xA0, 0x55, 0xF5},   // src | dst
		{"SRCAND", 0x88, 0x00, 0xA0, 0x55, 0x00},     // src & dst
		{"SRCINVERT", 0x66, 0x00, 0xA0, 0x55, 0xF5},  // src ^ dst
		{"PATCOPY", 0xF0, 0xAB, 0x00, 0x00, 0xAB},    // pat
		{"NOTSRCCOPY", 0x33, 0x00, 0xA0, 0x55, 0x5F}, // ~src
		{"MERGEPAINT", 0xBB, 0x00, 0xA0, 0x55, 0x5F}, // ~src | dst
	}
	for _, tt := range tests {
		got := ApplyROP3(tt.rop, tt.pat, tt.src, tt.dst)
		if got != tt.want {
			t.Errorf("ROP3(%s): ApplyROP3(0x%02X, 0x%02X, 0x%02X, 0x%02X) = 0x%02X, want 0x%02X",
				tt.name, tt.rop, tt.pat, tt.src, tt.dst, got, tt.want)
		}
	}
}

// TestDecodeDeltaPoints checks zero flags and signed short deltas.
func TestDecodeDeltaPoints(t *testing.T) {
	var dst [4]int
	if !decodeDeltaPoints([]byte{0x20, 10, 0x7b, 20}, dst[:]) || dst != [4]int{10, -5, 0, 20} {
		t.Fatalf("point deltas = %v", dst)
	}
}

// TestDecodeDeltaPointsTwoByteValue checks signed 15-bit deltas.
func TestDecodeDeltaPointsTwoByteValue(t *testing.T) {
	var dst [4]int
	if !decodeDeltaPoints([]byte{0, 0x81, 0x2c, 0xfe, 0xd4, 0xc0, 0, 0xbf, 0xff}, dst[:]) ||
		dst != [4]int{300, -300, -16384, 16383} {
		t.Fatalf("extended deltas = %v", dst)
	}
}

// TestDrawPolyline checks the length byte at the decoder/renderer
// boundary. Both Y deltas are omitted from this two-segment XOR line.
func TestDrawPolyline(t *testing.T) {
	data := []byte{9, 22, 0x77, 5, 0, 1, 0, 7, 0xff, 0, 0, 2, 3, 0x50, 5, 5}
	state := InitialState()
	seen := decodeBatch(t, &state, data, 1)
	if len(seen) != 1 || state.Polyline.VarLen != 3 || state.Polyline.VarBytes[0] != 0x50 {
		t.Fatalf("polyline data = %v", state.Polyline.VarBytes[:state.Polyline.VarLen])
	}
	fb := make([]byte, 20*4*4)
	x, y, w, h, _ := DrawPolyline(fb, 20, 4, &state.Polyline, nil, 24, nil)
	if x != 5 || y != 1 || w != 11 || h != 1 {
		t.Fatalf("polyline bounds = %d,%d %dx%d", x, y, w, h)
	}
	for px := 5; px <= 15; px++ {
		if fb[(2*20+px)*4] != 0xff {
			t.Errorf("missing pixel at x=%d", px)
		}
	}
}

// TestDrawEllipseSCFilled checks a solid ellipse.
func TestDrawEllipseSCFilled(t *testing.T) {
	w, h := 30, 30
	fb := make([]byte, w*h*4)
	s := &EllipseSCState{
		Left: 5, Top: 5, Right: 25, Bottom: 25,
		Rop2:     0x0D,
		FillMode: 1,        // filled
		Color:    0x00FF00, // green (wire: G in mid byte)
	}
	x, y, bw, bh := DrawEllipseSC(fb, w, h, s, 24, nil)
	if x != 5 || y != 5 || bw != 21 || bh != 21 {
		t.Errorf("bbox = (%d,%d,%d,%d), want (5,5,21,21)", x, y, bw, bh)
	}

	// Center (15,15) must be filled
	stride := w * 4
	off := (h-1-15)*stride + 15*4
	if fb[off+1] != 0xFF {
		t.Errorf("center pixel G=%d, want 255", fb[off+1])
	}

	// Corner outside the ellipse (5,5) should be empty
	off = (h-1-5)*stride + 5*4
	if fb[off+1] != 0 {
		t.Errorf("corner pixel G=%d, want 0", fb[off+1])
	}
}

// TestDrawEllipseSCOutline checks an unfilled ellipse.
func TestDrawEllipseSCOutline(t *testing.T) {
	w, h := 30, 30
	fb := make([]byte, w*h*4)
	s := &EllipseSCState{
		Left: 5, Top: 5, Right: 25, Bottom: 25,
		Rop2:     0x0D,
		FillMode: 0,        // outline
		Color:    0x0000FF, // red (wire: R in low byte)
	}
	DrawEllipseSC(fb, w, h, s, 24, nil)

	// Center should NOT be filled (outline only)
	stride := w * 4
	off := (h-1-15)*stride + 15*4
	if fb[off] != 0 {
		t.Errorf("center pixel R=%d, want 0 (outline only)", fb[off])
	}

	// Top of ellipse (x=15, y=5) should be drawn
	off = (h-1-5)*stride + 15*4
	if fb[off] != 0xFF {
		t.Errorf("top pixel R=%d, want 255", fb[off])
	}
}

// TestDecodeLineTo checks the ten LineTo fields.
func TestDecodeLineTo(t *testing.T) {
	var s LineToState
	// Build field data: all 10 fields present (flags = 0x03FF)
	var data [32]byte
	off := 0
	binary.LittleEndian.PutUint16(data[off:], 2) // backMode=OPAQUE
	off += 2
	binary.LittleEndian.PutUint16(data[off:], uint16(int16(10))) // startX
	off += 2
	binary.LittleEndian.PutUint16(data[off:], uint16(int16(20))) // startY
	off += 2
	binary.LittleEndian.PutUint16(data[off:], uint16(int16(100))) // endX
	off += 2
	binary.LittleEndian.PutUint16(data[off:], uint16(int16(50))) // endY
	off += 2
	data[off] = 0x00   // backColor B
	data[off+1] = 0xFF // backColor G
	data[off+2] = 0x00 // backColor R
	off += 3
	data[off] = 0x0D // rop2 = COPYPEN
	off++
	data[off] = 0x00 // penStyle
	off++
	data[off] = 0x01 // penWidth
	off++
	data[off] = 0xFF   // penColor B
	data[off+1] = 0x00 // penColor G
	data[off+2] = 0x00 // penColor R
	off += 3

	r := fieldReader{data: data[:], flags: 0x03FF}
	r.lineTo(&s)
	if r.failed || len(data)-len(r.data) != off {
		t.Errorf("consumed %d bytes, want %d", len(data)-len(r.data), off)
	}
	if s.BackMode != 2 {
		t.Errorf("BackMode = %d, want 2", s.BackMode)
	}
	if s.StartX != 10 || s.StartY != 20 {
		t.Errorf("Start = (%d,%d), want (10,20)", s.StartX, s.StartY)
	}
	if s.EndX != 100 || s.EndY != 50 {
		t.Errorf("End = (%d,%d), want (100,50)", s.EndX, s.EndY)
	}
	if s.Rop2 != 0x0D {
		t.Errorf("Rop2 = 0x%02X, want 0x0D", s.Rop2)
	}
	if s.PenColor != 0x0000FF {
		t.Errorf("PenColor = 0x%06X, want 0x0000FF", s.PenColor)
	}
}

// TestDecodeEllipseSC checks the seven solid ellipse fields.
func TestDecodeEllipseSC(t *testing.T) {
	var s EllipseSCState
	// All 7 fields present (flags = 0x7F)
	var data [16]byte
	off := 0
	binary.LittleEndian.PutUint16(data[off:], uint16(int16(5))) // left
	off += 2
	binary.LittleEndian.PutUint16(data[off:], uint16(int16(10))) // top
	off += 2
	binary.LittleEndian.PutUint16(data[off:], uint16(int16(50))) // right
	off += 2
	binary.LittleEndian.PutUint16(data[off:], uint16(int16(40))) // bottom
	off += 2
	data[off] = 0x0D // rop2
	off++
	data[off] = 0x01 // fillMode
	off++
	data[off] = 0x00   // color B
	data[off+1] = 0xFF // color G
	data[off+2] = 0x00 // color R
	off += 3

	r := fieldReader{data: data[:], flags: 0x7F}
	r.ellipseSC(&s)
	if r.failed || len(data)-len(r.data) != off {
		t.Errorf("consumed %d bytes, want %d", len(data)-len(r.data), off)
	}
	if s.Left != 5 || s.Top != 10 || s.Right != 50 || s.Bottom != 40 {
		t.Errorf("rect = (%d,%d,%d,%d), want (5,10,50,40)", s.Left, s.Top, s.Right, s.Bottom)
	}
	if s.Rop2 != 0x0D {
		t.Errorf("Rop2 = 0x%02X, want 0x0D", s.Rop2)
	}
	if s.FillMode != 1 {
		t.Errorf("FillMode = %d, want 1", s.FillMode)
	}
}
