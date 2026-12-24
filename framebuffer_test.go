package rdp

import (
	"bytes"
	"fmt"
	"image"
	"testing"
)

// TestWriteRect reads back a block written inside the framebuffer.
func TestWriteRect(t *testing.T) {
	fb := NewFramebuffer(4, 4)

	// Write a 2x2 block at (1, 1) — bottom-up BGRX
	src := make([]byte, 2*2*4)
	for i := 0; i < len(src); i += 4 {
		src[i] = 0xAA   // B
		src[i+1] = 0xBB // G
		src[i+2] = 0xCC // R
		src[i+3] = 0xFF // X
	}
	fb.WriteRect(1, 1, 2, 2, src)

	// Read it back
	dst := make([]byte, 2*2*4)
	fb.ReadRect(dst, 1, 1, 2, 2)
	if !bytes.Equal(dst, src) {
		t.Fatalf("read-back mismatch:\n  got  %x\n  want %x", dst, src)
	}
}

// TestWriteRect_Clipping writes a block past the bottom-right corner.
func TestWriteRect_Clipping(t *testing.T) {
	fb := NewFramebuffer(4, 4)

	// Write a 3x3 block at (2, 2) — should clip to 2x2
	src := make([]byte, 3*3*4)
	for i := range src {
		src[i] = 0x42
	}
	fb.WriteRect(2, 2, 3, 3, src)

	// The clipped region (2,2)-(3,3) should have data
	dst := make([]byte, 2*2*4)
	fb.ReadRect(dst, 2, 2, 2, 2)
	// Should have non-zero data
	allZero := true
	for _, b := range dst {
		if b != 0 {
			allZero = false
			break
		}
	}
	if allZero {
		t.Fatal("expected non-zero data in clipped region")
	}
}

// TestReadRect checks the byte count of a read inside the framebuffer.
func TestReadRect(t *testing.T) {
	fb := NewFramebuffer(4, 4)

	// Fill entire framebuffer
	for i := range fb.Pixels {
		fb.Pixels[i] = byte(i)
	}

	// Read back a sub-rect
	dst := make([]byte, 2*2*4)
	n := fb.ReadRect(dst, 0, 0, 2, 2)
	if n != 2*2*4 {
		t.Fatalf("ReadRect returned %d, want %d", n, 2*2*4)
	}
}

// TestCopyRect_NonOverlapping copies a block to a separate place.
func TestCopyRect_NonOverlapping(t *testing.T) {
	fb := NewFramebuffer(8, 8)

	// Write a pattern at (0, 0) 2x2
	src := make([]byte, 2*2*4)
	for i := 0; i < len(src); i += 4 {
		src[i] = 0x11
		src[i+1] = 0x22
		src[i+2] = 0x33
		src[i+3] = 0xFF
	}
	fb.WriteRect(0, 0, 2, 2, src)

	// Copy from (0,0) to (4,4)
	scratch := fb.CopyRect(4, 4, 0, 0, 2, 2, nil)
	if scratch == nil {
		t.Fatal("expected non-nil scratch")
	}

	// Read dest
	dst := make([]byte, 2*2*4)
	fb.ReadRect(dst, 4, 4, 2, 2)
	if !bytes.Equal(dst, src) {
		t.Fatalf("copy mismatch:\n  got  %x\n  want %x", dst, src)
	}
}

// TestCopyRect_Overlapping copies a block onto a place it overlaps.
func TestCopyRect_Overlapping(t *testing.T) {
	fb := NewFramebuffer(8, 8)

	// Write a pattern at (0, 0) 4x4
	src := make([]byte, 4*4*4)
	for i := 0; i < len(src); i += 4 {
		src[i] = byte(i / 4)
		src[i+1] = 0x22
		src[i+2] = 0x33
		src[i+3] = 0xFF
	}
	fb.WriteRect(0, 0, 4, 4, src)

	// Save original (0,0)-(3,3) before copy
	origDst := make([]byte, 4*4*4)
	fb.ReadRect(origDst, 0, 0, 4, 4)

	// Copy to overlapping position (2, 2) — overlaps the original
	fb.CopyRect(2, 2, 0, 0, 4, 4, nil)

	// Read back from (2,2) — should have original data from (0,0)
	dst := make([]byte, 4*4*4)
	fb.ReadRect(dst, 2, 2, 4, 4)
	if !bytes.Equal(dst, origDst) {
		t.Fatal("overlapping copy produced incorrect result")
	}
}

// TestResize checks the dimensions, stride and buffer after a resize.
func TestResize(t *testing.T) {
	fb := NewFramebuffer(4, 4)
	fb.Resize(8, 6)

	if fb.Width != 8 || fb.Height != 6 {
		t.Fatalf("after resize: %dx%d, want 8x6", fb.Width, fb.Height)
	}
	if fb.Stride != 8*4 {
		t.Fatalf("stride = %d, want %d", fb.Stride, 8*4)
	}
	if len(fb.Pixels) != 8*6*4 {
		t.Fatalf("pixels len = %d, want %d", len(fb.Pixels), 8*6*4)
	}
}

// TestWriteRectBpp_24bpp converts blue-first pixels to RGBA.
func TestWriteRectBpp_24bpp(t *testing.T) {
	fb := NewFramebuffer(4, 4)

	// 2x1 row of 24bpp BGR pixels
	src := []byte{0x10, 0x20, 0x30, 0x40, 0x50, 0x60}
	fb.WriteRectBpp(0, 0, 2, 1, 24, 2, src)

	// Read back as 32bpp
	dst := make([]byte, 2*1*4)
	fb.ReadRect(dst, 0, 0, 2, 1)

	want := []byte{0x30, 0x20, 0x10, 0xFF, 0x60, 0x50, 0x40, 0xFF}
	if !bytes.Equal(dst, want) {
		t.Fatalf("got %x, want %x", dst, want)
	}
}

// TestWriteRectBpp_16bpp_Strided skips the padding pixels of each row.
func TestWriteRectBpp_16bpp_Strided(t *testing.T) {
	// Simulate bitmap with srcW=4 but only cx=2 pixels should be rendered.
	// 16bpp RGB565: 0xFFFF = white, 0xF800 = red, 0x0000 = black (padding)
	fb := NewFramebuffer(4, 4)

	// 2 rows of 4 pixels each (srcW=4), but we only want 2 pixels (w=2)
	// Row 0 (bottom): white white pad pad
	// Row 1 (top):    red   red   pad pad
	src := []byte{
		0xFF, 0xFF, 0xFF, 0xFF, 0x00, 0x00, 0x00, 0x00, // row 0: white white black black
		0x00, 0xF8, 0x00, 0xF8, 0x00, 0x00, 0x00, 0x00, // row 1: red red black black
	}
	fb.WriteRectBpp(0, 0, 2, 2, 16, 4, src) // w=2, srcW=4

	dst := make([]byte, 2*2*4)
	fb.ReadRect(dst, 0, 0, 2, 2)

	// Bottom-up: row 0 is bottom of framebuffer, row 1 is top
	// Row 0 (bottom): two white pixels
	// Row 1 (top): two red pixels
	// White in RGBA: (FF, FF, FF, FF)
	// Red in RGBA: (FF, 00, 00, FF)
	want := []byte{
		0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, // row 0
		0xFF, 0x00, 0x00, 0xFF, 0xFF, 0x00, 0x00, 0xFF, // row 1
	}
	if !bytes.Equal(dst, want) {
		t.Fatalf("strided 16bpp:\ngot  %x\nwant %x", dst, want)
	}
}

// TestWriteRectBpp_32bpp_Strided copies RGBA rows with a padding pixel.
func TestWriteRectBpp_32bpp_Strided(t *testing.T) {
	// 32bpp with srcW=3 but only w=2 pixels rendered
	fb := NewFramebuffer(4, 4)

	// 1 row: pixel0(RGBA) pixel1(RGBA) padding(RGBA)
	src := []byte{
		0xAA, 0xBB, 0xCC, 0xFF, // pixel 0
		0x11, 0x22, 0x33, 0xFF, // pixel 1
		0x00, 0x00, 0x00, 0x00, // padding pixel
	}
	fb.WriteRectBpp(0, 0, 2, 1, 32, 3, src) // w=2, srcW=3

	dst := make([]byte, 2*1*4)
	fb.ReadRect(dst, 0, 0, 2, 1)

	want := []byte{0xAA, 0xBB, 0xCC, 0xFF, 0x11, 0x22, 0x33, 0xFF}
	if !bytes.Equal(dst, want) {
		t.Fatalf("strided 32bpp:\ngot  %x\nwant %x", dst, want)
	}
}

// edgePositions place a 3×2 rectangle inside a 5×4 framebuffer, across
// each edge and corner, and entirely outside it.
var edgePositions = [][2]int{{1, 1}, {-1, 1}, {3, 1}, {1, -1}, {1, 3}, {-2, -1}, {3, 3}, {6, 0}}

// rectRows encodes a 3×2 rectangle row by row, from the bottom row up
// unless topDown is set. Each row ends with pad bytes of 0xee.
func rectRows(topDown bool, pad int, pixel func(x, y int) []byte) []byte {
	data := make([]byte, 0, 64)
	for i := range 2 {
		y := 1 - i
		if topDown {
			y = i
		}
		for x := range 3 {
			data = append(data, pixel(x, y)...)
		}
		data = append(data, bytes.Repeat([]byte{0xee}, pad)...)
	}
	return data
}

// rgbaPixel is the RGBA form of depthPixel's 32 bpp color.
func rgbaPixel(x, y int) []byte {
	c := depthPixel(32, x, y).color
	return []byte{c[0], c[1], c[2], 0xff}
}

// TestFramebufferWriteEdges writes rectangles across every edge with
// each helper. Visible pixels keep their place in the rectangle; the
// rest of the framebuffer is unchanged.
func TestFramebufferWriteEdges(t *testing.T) {
	type writer struct {
		name  string
		write func(fb *Framebuffer, x, y int)
		color func(x, y int) (rgb, bool)
	}
	rgba := func(x, y int) (rgb, bool) { return depthPixel(32, x, y).color, true }
	writers := make([]writer, 0, 9)
	writers = append(writers, []writer{
		{"WriteRect", func(fb *Framebuffer, x, y int) {
			fb.WriteRect(x, y, 3, 2, rectRows(false, 0, rgbaPixel))
		}, rgba},
		{"WriteRectTopDown", func(fb *Framebuffer, x, y int) {
			fb.WriteRectTopDown(x, y, 3, 2, rectRows(true, 0, rgbaPixel))
		}, rgba},
		{"WriteRectStridedTopDown", func(fb *Framebuffer, x, y int) {
			fb.WriteRectStridedTopDown(x, y, 3, 2, rectRows(true, 8, rgbaPixel), 20)
		}, rgba},
		{"BlendRect", func(fb *Framebuffer, x, y int) {
			fb.BlendRect(x, y, 3, 2, rectRows(false, 0, func(x, y int) []byte {
				p := rgbaPixel(x, y)
				if x == 1 {
					p[3] = 0
				}
				return p
			}))
		}, func(x, y int) (rgb, bool) { return depthPixel(32, x, y).color, x != 1 }},
	}...)
	for _, bpp := range []int{32, 24, 16, 15, 8} {
		size := bppToBytes(bpp)
		writers = append(writers, writer{fmt.Sprintf("WriteRectBpp %d", bpp), func(fb *Framebuffer, x, y int) {
			for i := range 256 {
				fb.Palette[i] = paletteColor(i)
			}
			// A fourth pixel of padding per row; srcW counts it.
			// 32 bpp input is already RGBA.
			fb.WriteRectBpp(x, y, 3, 2, bpp, 4, rectRows(false, size, func(x, y int) []byte {
				if bpp == 32 {
					return rgbaPixel(x, y)
				}
				return depthPixel(bpp, x, y).wire
			}))
		}, func(x, y int) (rgb, bool) { return depthPixel(bpp, x, y).color, true }})
	}
	for _, w := range writers {
		for _, pos := range edgePositions {
			t.Run(fmt.Sprintf("%s at %v", w.name, pos), func(t *testing.T) {
				f := newDrawFixture(t, 5, 4)
				w.write(f.c.framebuf, pos[0], pos[1])
				f.expect(func(x, y int, old rgb) rgb {
					if !inRect(x, y, pos[0], pos[1], 3, 2) {
						return old
					}
					if c, ok := w.color(x-pos[0], y-pos[1]); ok {
						return c
					}
					return old
				})
			})
		}
	}
}

// TestFramebufferReadEdges reads rectangles across every edge. Visible
// pixels keep their place in the caller's bottom-up layout, and bytes
// for the others stay as they were.
func TestFramebufferReadEdges(t *testing.T) {
	for _, pos := range edgePositions {
		f := newDrawFixture(t, 5, 4)
		dst := bytes.Repeat([]byte{0x5a}, 3*2*4)
		visible := 0
		want := rectRows(false, 0, func(x, y int) []byte {
			sx, sy := pos[0]+x, pos[1]+y
			if sx < 0 || sy < 0 || sx >= 5 || sy >= 4 {
				return []byte{0x5a, 0x5a, 0x5a, 0x5a}
			}
			visible++
			c := startColor(sx, sy)
			return []byte{c[0], c[1], c[2], 0xff}
		})
		if n := f.c.framebuf.ReadRect(dst, pos[0], pos[1], 3, 2); n != visible*4 || !bytes.Equal(dst, want) {
			t.Fatalf("ReadRect at %v = %d bytes %x, want %d bytes %x", pos, n, dst, visible*4, want)
		}
	}
}

// TestCopyRectEdges copies from and to rectangles that cross the left
// and right edges. Only pixels with a source on the screen change.
func TestCopyRectEdges(t *testing.T) {
	for _, tc := range []struct {
		dstX, dstY, srcX, srcY, w, h int
		want                         map[[2]int][2]int
	}{
		{2, 0, -1, 0, 3, 1, map[[2]int][2]int{{3, 0}: {0, 0}, {4, 0}: {1, 0}}},
		{4, 1, 0, 1, 3, 2, map[[2]int][2]int{{4, 1}: {0, 1}, {4, 2}: {0, 2}}},
		{0, 3, 1, 2, 2, 2, map[[2]int][2]int{{0, 3}: {1, 2}, {1, 3}: {2, 2}}},
		{0, 1, 2, -1, 1, 2, map[[2]int][2]int{{0, 2}: {2, 0}}},
	} {
		f := newDrawFixture(t, 5, 4)
		f.c.framebuf.CopyRect(tc.dstX, tc.dstY, tc.srcX, tc.srcY, tc.w, tc.h, nil)
		f.expect(func(x, y int, old rgb) rgb {
			if src, ok := tc.want[[2]int{x, y}]; ok {
				return startColor(src[0], src[1])
			}
			return old
		})
	}
}

// TestFramebufferShortBuffers leaves the framebuffer and the caller's
// buffer unchanged when either is too short for the rectangle.
func TestFramebufferShortBuffers(t *testing.T) {
	full := rectRows(false, 0, rgbaPixel)
	writes := map[string]func(fb *Framebuffer){
		"WriteRect":    func(fb *Framebuffer) { fb.WriteRect(1, 1, 3, 2, full[:len(full)-1]) },
		"WriteRectBpp": func(fb *Framebuffer) { fb.WriteRectBpp(1, 1, 3, 2, 32, 4, full) },
		"narrow stride": func(fb *Framebuffer) {
			fb.WriteRectStridedTopDown(1, 1, 3, 2, append(full, 0, 0, 0, 0), 8)
		},
	}
	for name, write := range writes {
		f := newDrawFixture(t, 5, 4)
		write(f.c.framebuf)
		t.Run(name, func(*testing.T) { f.expect(unchanged) })
	}
	f := newDrawFixture(t, 5, 4)
	dst := bytes.Repeat([]byte{0x5a}, 3*2*4-1)
	if n := f.c.framebuf.ReadRect(dst, 1, 1, 3, 2); n != 0 || bytes.ContainsFunc(dst, func(r rune) bool { return r != 0x5a }) {
		t.Fatalf("ReadRect into a short buffer = %d, %x", n, dst)
	}
}

// rectClient returns a client whose w×h framebuffer holds, in each
// pixel, its column, its row from the top, 7 and 255.
func rectClient(t *testing.T, w, h int) *Client {
	t.Helper()
	c, err := NewClient(&Options{Host: "example.invalid", Username: "test", Width: 320, Height: 240})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	c.framebuf = NewFramebuffer(w, h)
	for y := range h {
		for x := range w {
			at := (h-1-y)*c.framebuf.Stride + x*4 // the rows are stored bottom-up
			copy(c.framebuf.Pixels[at:], []byte{byte(x), byte(y), 7, 255})
		}
	}
	return c
}

// readRect calls FramebufferWriteRectTopDown and reports a panic as a
// failure: no rectangle may crash the viewer.
func readRect(t *testing.T, c *Client, dst []byte, r image.Rectangle) (got image.Rectangle) {
	t.Helper()
	defer func() {
		if v := recover(); v != nil {
			t.Errorf("FramebufferWriteRectTopDown(%d bytes, %v) panicked: %v", len(dst), r, v)
		}
	}()
	return c.FramebufferWriteRectTopDown(dst, r)
}

// TestFramebufferWriteRectTopDown copies rectangles of a 5×4 framebuffer:
// the rows come top-down and without padding, a rectangle that reaches
// past an edge gives the part inside, and one outside, a buffer that is
// too small or a missing framebuffer copy nothing.
func TestFramebufferWriteRectTopDown(t *testing.T) {
	c := rectClient(t, 5, 4)
	pixels := func(r image.Rectangle) []byte {
		var want []byte
		for y := r.Min.Y; y < r.Max.Y; y++ {
			for x := r.Min.X; x < r.Max.X; x++ {
				want = append(want, byte(x), byte(y), 7, 255)
			}
		}
		return want
	}
	for _, tc := range []struct {
		name     string
		ask, got image.Rectangle
	}{
		{"inside", image.Rect(1, 1, 4, 3), image.Rect(1, 1, 4, 3)},
		{"one pixel", image.Rect(4, 3, 5, 4), image.Rect(4, 3, 5, 4)},
		{"whole", image.Rect(0, 0, 5, 4), image.Rect(0, 0, 5, 4)},
		{"past the right and bottom", image.Rect(3, 2, 9, 9), image.Rect(3, 2, 5, 4)},
		{"past the left and top", image.Rect(-3, -2, 2, 1), image.Rect(0, 0, 2, 1)},
		{"larger than the framebuffer", image.Rect(-100, -100, 1<<20, 1<<20), image.Rect(0, 0, 5, 4)},
		{"outside", image.Rect(5, 0, 8, 2), image.Rectangle{}},
		{"empty", image.Rect(2, 2, 2, 3), image.Rectangle{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dst := bytes.Repeat([]byte{0xEE}, 5*4*4+4)
			got := readRect(t, c, dst, tc.ask)
			n := tc.got.Dx() * tc.got.Dy() * 4
			if got != tc.got || !bytes.Equal(dst[:n], pixels(tc.got)) {
				t.Errorf("copied %v as %v, want %v as %v", got, dst[:n], tc.got, pixels(tc.got))
			}
			if rest := dst[n:]; !bytes.Equal(rest, bytes.Repeat([]byte{0xEE}, len(rest))) {
				t.Errorf("wrote past the rectangle's %d bytes: %v", n, rest)
			}
		})
	}

	short := bytes.Repeat([]byte{0xEE}, 3*2*4-1)
	if got := readRect(t, c, short, image.Rect(1, 1, 4, 3)); !got.Empty() || !bytes.Equal(short, bytes.Repeat([]byte{0xEE}, len(short))) {
		t.Errorf("a buffer one byte too small: copied %v into %v", got, short)
	}
	c.framebuf = nil
	if got := readRect(t, c, make([]byte, 64), image.Rect(0, 0, 2, 2)); !got.Empty() {
		t.Errorf("without a framebuffer: copied %v", got)
	}
}

// BenchmarkFramebufferCopy compares the copy of a whole frame, which the
// desktop viewer made for every batch of ordinary updates, with the
// copy of a 16×16 rectangle, at three screen sizes.
func BenchmarkFramebufferCopy(b *testing.B) {
	for _, size := range []image.Point{{1280, 1024}, {1920, 1080}, {3840, 2160}} {
		c := &Client{framebuf: NewFramebuffer(size.X, size.Y)}
		dst := make([]byte, size.X*size.Y*4)
		b.Run(fmt.Sprintf("%dx%d/frame", size.X, size.Y), func(b *testing.B) {
			b.SetBytes(int64(len(dst)))
			for b.Loop() {
				c.FramebufferWriteTopDown(dst)
			}
		})
		b.Run(fmt.Sprintf("%dx%d/rectangle", size.X, size.Y), func(b *testing.B) {
			for b.Loop() {
				c.FramebufferWriteRectTopDown(dst, image.Rect(100, 100, 116, 116))
			}
		})
	}
}
