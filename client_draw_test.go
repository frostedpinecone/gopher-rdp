package rdp

import (
	"bytes"
	"slices"
	"testing"

	"github.com/frostedpinecone/gopher-rdp/protocol/orders"
	"github.com/frostedpinecone/gopher-rdp/protocol/pdu"
)

// rgb is a pixel's red, green and blue bytes.
type rgb = [3]byte

// Colors in the 24-bit wire layout decode as red, green, blue from the
// low byte upwards.
const (
	wireFore = 0x605040 // decodes to fore
	wireBack = 0x302010 // decodes to back
)

// fore and back are the decoded brush colors.
var (
	fore = rgb{0x40, 0x50, 0x60}
	back = rgb{0x10, 0x20, 0x30}
)

// startColor gives every framebuffer pixel up to 16×16 its own color,
// with channels that differ from each other.
func startColor(x, y int) rgb {
	v := byte(x*16 + y)
	return rgb{v, v ^ 0x5a, ^v}
}

// entryColor gives every cached bitmap pixel its own color, distinct
// from the framebuffer's.
func entryColor(x, y int) rgb {
	v := byte(0xa0 + x*8 + y)
	return rgb{v, v ^ 0x33, v + 0x40}
}

// brushColor gives every pixel of an 8×8 color brush its own color.
func brushColor(i int) rgb {
	return rgb{byte(i * 3), byte(0x80 + i), byte(0xf0 - i)}
}

// inRect reports whether (x, y) lies in the w×h rectangle at (rx, ry).
func inRect(x, y, rx, ry, w, h int) bool {
	return x >= rx && x < rx+w && y >= ry && y < ry+h
}

// xor3, and3 and not3 combine colors channel by channel.
func xor3(a, b rgb) rgb { return rgb{a[0] ^ b[0], a[1] ^ b[1], a[2] ^ b[2]} }

// and3 keeps the bits set in both colors.
func and3(a, b rgb) rgb { return rgb{a[0] & b[0], a[1] & b[1], a[2] & b[2]} }

// not3 inverts every channel.
func not3(a rgb) rgb { return rgb{^a[0], ^a[1], ^a[2]} }

// drawFixture drives drawing orders through a client whose framebuffer
// pixels all differ, and records each update sent to the display.
type drawFixture struct {
	t       testing.TB
	c       *Client
	updates []BitmapUpdate
}

// newDrawFixture fills a w×h framebuffer with startColor and gives
// cache 0 four slots.
func newDrawFixture(tb testing.TB, w, h int) *drawFixture {
	tb.Helper()
	f := &drawFixture{t: tb, c: &Client{logPdu: discardLogger, serverBpp: 24, framebuf: NewFramebuffer(w, h)}}
	f.c.bitmapCache.Init([orders.NumBitmapCaches]int{4})
	for y := range h {
		for x := range w {
			c := startColor(x, y)
			copy(f.c.framebuf.Pixels[f.offset(x, y):], c[:])
		}
	}
	f.c.OnBitmap(func(u *BitmapUpdate) {
		got := *u
		got.Data = slices.Clone(u.Data)
		f.updates = append(f.updates, got)
	})
	return f
}

// offset locates a top-down pixel in the bottom-up framebuffer.
func (f *drawFixture) offset(x, y int) int {
	fb := f.c.framebuf
	return ((fb.Height-1-y)*fb.Width + x) * 4
}

// pixel returns the four bytes of a framebuffer pixel.
func (f *drawFixture) pixel(x, y int) [4]byte {
	return [4]byte(f.c.framebuf.Pixels[f.offset(x, y):])
}

// cacheEntry stores a w×h bottom-up bitmap of entryColor in cache 0,
// index 1.
func (f *drawFixture) cacheEntry(w, h int) {
	data := make([]byte, 0, w*h*4)
	for y := h - 1; y >= 0; y-- {
		for x := range w {
			c := entryColor(x, y)
			data = append(data, c[0], c[1], c[2], 0xff)
		}
	}
	f.c.bitmapCache.Set(0, 1, w, h, data)
}

// colorBrush stores a brush of brushColor pixels at a cache index.
func (f *drawFixture) colorBrush(index uint8) {
	var b orders.CachedBrush
	for i := range 64 {
		c := brushColor(i)
		copy(b.Data[i*4:], []byte{c[0], c[1], c[2], 0xff})
	}
	f.c.brushCache.Set(index, &b)
}

// draw executes one primary order, bounded when bounds is not nil.
func (f *drawFixture) draw(typ byte, bounds *orders.Bounds, state *orders.DecoderState) {
	ord := orders.Order{Type: typ, HasBounds: bounds != nil}
	if bounds != nil {
		state.Bounds = *bounds
	}
	f.c.executeOrder(state, &ord)
}

// expect compares every pixel with want, given its starting color, and
// requires an opaque alpha byte.
func (f *drawFixture) expect(want func(x, y int, old rgb) rgb) {
	f.t.Helper()
	fb := f.c.framebuf
	for y := range fb.Height {
		for x := range fb.Width {
			w := want(x, y, startColor(x, y))
			if got := f.pixel(x, y); got != [4]byte{w[0], w[1], w[2], 0xff} {
				f.t.Fatalf("pixel (%d,%d) = %v, want %v", x, y, got, w)
			}
		}
	}
}

// expectUpdate requires one update for the rectangle, carrying the
// framebuffer's pixels there from the bottom row up. A zero width
// requires no update.
func (f *drawFixture) expectUpdate(r [4]int) {
	f.t.Helper()
	x, y, w, h := r[0], r[1], r[2], r[3]
	if w == 0 {
		if len(f.updates) != 0 {
			u := f.updates[0]
			f.t.Fatalf("unexpected update %d,%d %dx%d", u.X, u.Y, u.Width, u.Height)
		}
		return
	}
	if len(f.updates) != 1 {
		f.t.Fatalf("%d updates, want 1", len(f.updates))
	}
	u := f.updates[0]
	if u.X != x || u.Y != y || u.Width != w || u.Height != h || u.BitsPerPixel != 32 {
		f.t.Fatalf("update %d,%d %dx%d at %d bpp, want %d,%d %dx%d",
			u.X, u.Y, u.Width, u.Height, u.BitsPerPixel, x, y, w, h)
	}
	want := make([]byte, 0, w*h*4)
	for row := y + h - 1; row >= y; row-- {
		off := f.offset(x, row)
		want = append(want, f.c.framebuf.Pixels[off:off+w*4]...)
	}
	if !bytes.Equal(u.Data, want) {
		f.t.Fatalf("update data = %v, want %v", u.Data, want)
	}
}

// drawCase is one order on a fresh fixture with its expected pixels and
// update rectangle (x, y, width, height; zero width for none).
type drawCase struct {
	name   string
	w, h   int
	setup  func(*drawFixture)
	bounds *orders.Bounds
	order  func(*orders.DecoderState) byte
	want   func(x, y int, old rgb) rgb
	update [4]int
}

// run draws the case's order and checks the result.
func (dc *drawCase) run(t *testing.T) {
	f := newDrawFixture(t, dc.w, dc.h)
	if dc.setup != nil {
		dc.setup(f)
	}
	state := orders.InitialState()
	typ := dc.order(&state)
	f.draw(typ, dc.bounds, &state)
	f.expect(dc.want)
	f.expectUpdate(dc.update)
}

// runDrawCases runs each case as a subtest.
func runDrawCases(t *testing.T, cases []drawCase) {
	t.Helper()
	for i := range cases {
		t.Run(cases[i].name, cases[i].run)
	}
}

// unchanged keeps every pixel.
func unchanged(_, _ int, old rgb) rgb { return old }

// TestDstBlt checks destination-only raster operations, clipping to the
// framebuffer and to the order's bounds.
func TestDstBlt(t *testing.T) {
	dst := func(left, top, w, h int16, rop byte) func(*orders.DecoderState) byte {
		return func(s *orders.DecoderState) byte {
			s.DstBlt = orders.DstBltState{Left: left, Top: top, Width: w, Height: h, Rop: rop}
			return orders.OrderDstBlt
		}
	}
	runDrawCases(t, []drawCase{{
		name: "DSTINVERT", w: 4, h: 3, order: dst(1, 1, 2, 2, 0x55),
		want: func(x, y int, old rgb) rgb {
			if inRect(x, y, 1, 1, 2, 2) {
				return not3(old)
			}
			return old
		},
		update: [4]int{1, 1, 2, 2},
	}, {
		name: "DSTINVERT bounded on the left", w: 8, h: 1, order: dst(0, 0, 4, 1, 0x55),
		bounds: &orders.Bounds{Left: 2, Top: 0, Right: 7, Bottom: 0},
		want: func(x, _ int, old rgb) rgb {
			if x == 2 || x == 3 {
				return not3(old)
			}
			return old
		},
		update: [4]int{2, 0, 2, 1},
	}, {
		name: "BLACKNESS clipped", w: 4, h: 3, order: dst(-1, -1, 3, 3, 0x00),
		bounds: &orders.Bounds{Left: 0, Top: 1, Right: 2, Bottom: 5},
		want: func(x, y int, old rgb) rgb {
			if inRect(x, y, 0, 1, 2, 1) {
				return rgb{}
			}
			return old
		},
		update: [4]int{0, 1, 2, 1},
	}, {
		name: "WHITENESS", w: 4, h: 3, order: dst(0, 0, 4, 3, 0xff),
		want:   func(_, _ int, _ rgb) rgb { return rgb{0xff, 0xff, 0xff} },
		update: [4]int{0, 0, 4, 3},
	}, {
		// Without a source, SRCCOPY reads white.
		name: "SRCCOPY", w: 4, h: 3, order: dst(0, 2, 3, 1, 0xcc),
		want: func(x, y int, old rgb) rgb {
			if inRect(x, y, 0, 2, 3, 1) {
				return rgb{0xff, 0xff, 0xff}
			}
			return old
		},
		update: [4]int{0, 2, 3, 1},
	}, {
		name: "empty", w: 4, h: 3, order: dst(1, 1, 0, 2, 0x55), want: unchanged,
	}, {
		name: "outside bounds", w: 4, h: 3, order: dst(0, 0, 2, 2, 0x55), want: unchanged,
		bounds: &orders.Bounds{Left: 3, Top: 0, Right: 3, Bottom: 0},
	}})
}

// patBlt sets a PatBlt with the given brush, using fore and back.
func patBlt(left, top, w, h int16, rop, style, hatch byte, orgX, orgY uint8) func(*orders.DecoderState) byte {
	return func(s *orders.DecoderState) byte {
		s.PatBlt = orders.PatBltState{
			Left: left, Top: top, Width: w, Height: h, Rop: rop,
			ForeColor: wireFore, BackColor: wireBack,
			BrushOrgX: orgX, BrushOrgY: orgY, BrushStyle: style, BrushHatch: hatch,
		}
		return orders.OrderPatBlt
	}
}

// monoBrush stores a monochrome brush whose rows each set one bit,
// moving right one column per row from the top left.
func monoBrush(f *drawFixture) {
	f.c.brushCache.Set(5, &orders.CachedBrush{
		Mono: true, MonoData: [8]byte{0x80, 0x40, 0x20, 0x10, 0x08, 0x04, 0x02, 0x01},
	})
}

// onDiagonal reports where monoBrush has a set bit for the origin.
func onDiagonal(x, y, orgX, orgY int) bool {
	return (x-orgX)&7 == (y-orgY)&7
}

// diagonal paints monoBrush's set bits with back and the rest with
// fore, as PATCOPY does.
func diagonal(orgX, orgY int) func(x, y int) rgb {
	return func(x, y int) rgb {
		if onDiagonal(x, y, orgX, orgY) {
			return back
		}
		return fore
	}
}

// brushAt returns brushColor's pixel for a screen position.
func brushAt(x, y, orgX, orgY int) rgb {
	return brushColor(((y-orgY)&7)*8 + (x-orgX)&7)
}

// TestPatBlt checks solid, hollow, hatched, cached and pattern brushes
// against independent pixel formulas.
func TestPatBlt(t *testing.T) {
	inside := func(rx, ry, w, h int, color func(x, y int, old rgb) rgb) func(x, y int, old rgb) rgb {
		return func(x, y int, old rgb) rgb {
			if inRect(x, y, rx, ry, w, h) {
				return color(x, y, old)
			}
			return old
		}
	}
	runDrawCases(t, []drawCase{{
		name: "solid PATCOPY", w: 4, h: 3, order: patBlt(0, 1, 3, 2, 0xf0, 0, 0, 0, 0),
		want:   inside(0, 1, 3, 2, func(_, _ int, _ rgb) rgb { return fore }),
		update: [4]int{0, 1, 3, 2},
	}, {
		name: "solid PATINVERT", w: 4, h: 3, order: patBlt(1, 0, 3, 3, 0x5a, 0, 0, 0, 0),
		want:   inside(1, 0, 3, 3, func(_, _ int, old rgb) rgb { return xor3(fore, old) }),
		update: [4]int{1, 0, 3, 3},
	}, {
		name: "BLACKNESS ignores the brush", w: 4, h: 3, setup: monoBrush,
		order:  patBlt(0, 0, 2, 2, 0x00, 0x80, 5, 0, 0),
		want:   inside(0, 0, 2, 2, func(_, _ int, _ rgb) rgb { return rgb{} }),
		update: [4]int{0, 0, 2, 2},
	}, {
		name: "WHITENESS", w: 4, h: 3, order: patBlt(2, 1, 2, 2, 0xff, 0, 0, 0, 0),
		want:   inside(2, 1, 2, 2, func(_, _ int, _ rgb) rgb { return rgb{0xff, 0xff, 0xff} }),
		update: [4]int{2, 1, 2, 2},
	}, {
		name: "hollow", w: 4, h: 3, order: patBlt(0, 0, 4, 3, 0xf0, 1, 0, 0, 0), want: unchanged,
	}, {
		name: "hollow BLACKNESS", w: 4, h: 3, order: patBlt(1, 1, 2, 2, 0x00, 1, 0, 0, 0),
		want:   inside(1, 1, 2, 2, func(_, _ int, _ rgb) rgb { return rgb{} }),
		update: [4]int{1, 1, 2, 2},
	}, {
		name: "hollow WHITENESS", w: 4, h: 3, order: patBlt(0, 0, 1, 3, 0xff, 1, 0, 0, 0),
		want:   inside(0, 0, 1, 3, func(_, _ int, _ rgb) rgb { return rgb{0xff, 0xff, 0xff} }),
		update: [4]int{0, 0, 1, 3},
	}, {
		// HS_VERTICAL sets column 4; see the roadmap on hatch colors.
		name: "hatched PATINVERT", w: 8, h: 2, order: patBlt(0, 0, 8, 2, 0x5a, 2, 1, 2, 0),
		want: func(x, _ int, old rgb) rgb {
			if x == 6 {
				return xor3(back, old)
			}
			return xor3(fore, old)
		},
		update: [4]int{0, 0, 8, 2},
	}, {
		// HS_DIAGCROSS, the last hatch, sets both diagonals.
		name: "last hatch", w: 8, h: 8, order: patBlt(0, 0, 8, 8, 0xf0, 2, 5, 0, 0),
		want: func(x, y int, _ rgb) rgb {
			if x == y || x == 7-y {
				return back
			}
			return fore
		},
		update: [4]int{0, 0, 8, 8},
	}, {
		name: "unknown hatch", w: 4, h: 3, order: patBlt(0, 0, 4, 3, 0xf0, 2, 6, 0, 0),
		want:   func(_, _ int, _ rgb) rgb { return back },
		update: [4]int{0, 0, 4, 3},
	}, {
		name: "cached mono PATCOPY clipped", w: 4, h: 3, setup: monoBrush,
		bounds: &orders.Bounds{Left: 1, Top: 0, Right: 9, Bottom: 1},
		order:  patBlt(-2, -1, 6, 4, 0xf0, 0x81, 5, 1, 2),
		want: inside(1, 0, 3, 2, func(x, y int, _ rgb) rgb {
			return diagonal(1, 2)(x, y)
		}),
		update: [4]int{1, 0, 3, 2},
	}, {
		name: "cached mono PATINVERT", w: 8, h: 8, setup: monoBrush,
		order: patBlt(0, 0, 8, 8, 0x5a, 0x80, 5, 3, 1),
		want: func(x, y int, old rgb) rgb {
			return xor3(diagonal(3, 1)(x, y), old)
		},
		update: [4]int{0, 0, 8, 8},
	}, {
		name: "cached color PATCOPY", w: 8, h: 8, setup: func(f *drawFixture) { f.colorBrush(7) },
		order:  patBlt(0, 0, 8, 8, 0xf0, 0x80, 7, 1, 2),
		want:   func(x, y int, _ rgb) rgb { return brushAt(x, y, 1, 2) },
		update: [4]int{0, 0, 8, 8},
	}, {
		name: "cached color PATINVERT", w: 8, h: 8, setup: func(f *drawFixture) { f.colorBrush(7) },
		order:  patBlt(0, 0, 8, 8, 0x5a, 0x80, 7, 6, 3),
		want:   func(x, y int, old rgb) rgb { return xor3(brushAt(x, y, 6, 3), old) },
		update: [4]int{0, 0, 8, 8},
	}, {
		name: "missing cached brush", w: 4, h: 3, order: patBlt(0, 0, 4, 3, 0xf0, 0x80, 9, 0, 0),
		want:   func(_, _ int, _ rgb) rgb { return back },
		update: [4]int{0, 0, 4, 3},
	}})
}

// TestPatBltPatternBrushWire decodes the pattern brush example from
// MS-RDPEGDI 2.2.2.2.1.1.2.3: BrushHatch holds the bottom row and
// BrushExtra the rows above it, penultimate first. The pattern is a
// line sloping down from the top left; set bits use BackColor.
func TestPatBltPatternBrushWire(t *testing.T) {
	f := newDrawFixture(t, 8, 8)
	packet := []byte{
		0x09, 0x01, 0xff, 0x0f, // standard, type change, PatBlt, 12 fields
		0, 0, 0, 0, 8, 0, 8, 0, 0xf0, // rectangle, PATCOPY
		0x10, 0x20, 0x30, 0x40, 0x50, 0x60, // BackColor, ForeColor
		1, 2, 3, 0x01, // origin, BS_PATTERN, bottom row
		0x02, 0x04, 0x08, 0x10, 0x20, 0x40, 0x80,
	}
	orders.DecodeOrders(&f.c.orderState, packet, 1, f.c.executeOrder)
	if f.c.orderState.DebugBailReason != "" {
		t.Fatal(f.c.orderState.DebugBailReason)
	}
	f.expect(func(x, y int, _ rgb) rgb { return diagonal(1, 2)(x, y) })
	f.expectUpdate([4]int{0, 0, 8, 8})
}

// scrBlt sets a ScrBlt from a source position.
func scrBlt(left, top, w, h, srcX, srcY int16, rop byte) func(*orders.DecoderState) byte {
	return func(s *orders.DecoderState) byte {
		s.ScrBlt = orders.ScrBltState{Left: left, Top: top, Width: w, Height: h, Rop: rop, SrcLeft: srcX, SrcTop: srcY}
		return orders.OrderScrBlt
	}
}

// TestScrBlt checks overlapping copies, source operations and sources
// that lie partly outside the screen. Destination pixels whose source
// is off screen keep their color.
func TestScrBlt(t *testing.T) {
	runDrawCases(t, []drawCase{{
		name: "SRCCOPY overlapping", w: 4, h: 2, order: scrBlt(1, 0, 3, 2, 0, 0, 0xcc),
		want: func(x, y int, old rgb) rgb {
			if x >= 1 {
				return startColor(x-1, y)
			}
			return old
		},
		update: [4]int{1, 0, 3, 2},
	}, {
		name: "SRCINVERT", w: 4, h: 2, order: scrBlt(0, 0, 2, 1, 1, 1, 0x66),
		want: func(x, y int, old rgb) rgb {
			if y == 0 && x < 2 {
				return xor3(startColor(x+1, 1), old)
			}
			return old
		},
		update: [4]int{0, 0, 2, 1},
	}, {
		name: "SRCCOPY source left of the screen", w: 4, h: 1, order: scrBlt(1, 0, 2, 1, -1, 0, 0xcc),
		want: func(x, _ int, old rgb) rgb {
			if x == 2 {
				return startColor(0, 0)
			}
			return old
		},
		update: [4]int{2, 0, 1, 1},
	}, {
		name: "SRCINVERT source below the screen", w: 3, h: 2, order: scrBlt(0, 0, 2, 2, 1, 1, 0x66),
		want: func(x, y int, old rgb) rgb {
			if y == 0 && x < 2 {
				return xor3(startColor(x+1, 1), old)
			}
			return old
		},
		update: [4]int{0, 0, 2, 1},
	}, {
		name: "SRCCOPY bounded", w: 4, h: 2, order: scrBlt(0, 0, 2, 2, 2, 0, 0xcc),
		bounds: &orders.Bounds{Left: 1, Top: 1, Right: 3, Bottom: 1},
		want: func(x, y int, old rgb) rgb {
			if x == 1 && y == 1 {
				return startColor(3, 1)
			}
			return old
		},
		update: [4]int{1, 1, 1, 1},
	}})
}

// memBlt sets a MemBlt from cache 0, index 1. The high byte of the
// cache ID carries palette information and must be ignored.
func memBlt(left, top, w, h, srcX, srcY int16, rop byte) func(*orders.DecoderState) byte {
	return func(s *orders.DecoderState) byte {
		s.MemBlt = orders.MemBltState{
			CacheID: 0x0100, CacheIndex: 1, Left: left, Top: top, Width: w, Height: h,
			Rop: rop, SrcLeft: srcX, SrcTop: srcY,
		}
		return orders.OrderMemBlt
	}
}

// TestMemBlt checks cached bitmaps clipped by their own size, the
// framebuffer and the order's bounds.
func TestMemBlt(t *testing.T) {
	entry := func(f *drawFixture) { f.cacheEntry(3, 2) }
	runDrawCases(t, []drawCase{{
		name: "SRCCOPY source clipped", w: 4, h: 3, setup: entry, order: memBlt(0, 0, 3, 3, -1, 0, 0xcc),
		want: func(x, y int, old rgb) rgb {
			if inRect(x, y, 1, 0, 2, 2) {
				return entryColor(x-1, y)
			}
			return old
		},
		update: [4]int{1, 0, 2, 2},
	}, {
		name: "SRCAND clipped", w: 4, h: 3, setup: entry, order: memBlt(2, 1, 3, 2, 0, 0, 0x88),
		bounds: &orders.Bounds{Left: 0, Top: 0, Right: 3, Bottom: 1},
		want: func(x, y int, old rgb) rgb {
			if inRect(x, y, 2, 1, 2, 1) {
				return and3(entryColor(x-2, 0), old)
			}
			return old
		},
		update: [4]int{2, 1, 2, 1},
	}, {
		name: "SRCCOPY from the second row", w: 4, h: 3, setup: entry, order: memBlt(0, 0, 3, 2, 0, 1, 0xcc),
		want: func(x, y int, old rgb) rgb {
			if y == 0 && x < 3 {
				return entryColor(x, 1)
			}
			return old
		},
		update: [4]int{0, 0, 3, 1},
	}, {
		name: "SRCCOPY above the screen", w: 4, h: 3, setup: entry, order: memBlt(1, -1, 2, 2, 0, 0, 0xcc),
		want: func(x, y int, old rgb) rgb {
			if inRect(x, y, 1, 0, 2, 1) {
				return entryColor(x-1, 1)
			}
			return old
		},
		update: [4]int{1, 0, 2, 1},
	}, {
		name: "cache miss", w: 4, h: 3, order: memBlt(0, 0, 2, 2, 0, 0, 0xcc), want: unchanged,
	}})
}

// mem3Blt sets a Mem3Blt from cache 0, index 1, with a brush.
func mem3Blt(left, top, w, h, srcX, srcY int16, rop, style, hatch byte, orgX, orgY uint8) func(*orders.DecoderState) byte {
	return func(s *orders.DecoderState) byte {
		s.Mem3Blt = orders.Mem3BltState{
			CacheID: 0x0200, CacheIndex: 1, Left: left, Top: top, Width: w, Height: h,
			Rop: rop, SrcLeft: srcX, SrcTop: srcY, ForeColor: wireFore, BackColor: wireBack,
			BrushOrgX: orgX, BrushOrgY: orgY, BrushStyle: style, BrushHatch: hatch,
			BrushExtra: [7]byte{0x40, 0x20, 0x10, 0x08, 0x04, 0x02, 0x01},
		}
		return orders.OrderMem3Blt
	}
}

// TestMem3Blt checks MERGECOPY (pattern AND source) with every brush
// kind, and the brushes that fall back to the foreground color.
func TestMem3Blt(t *testing.T) {
	entry := func(f *drawFixture) { f.cacheEntry(3, 3) }
	merged := func(pattern func(x, y int) rgb) func(x, y int, old rgb) rgb {
		return func(x, y int, old rgb) rgb {
			if x < 3 && y < 3 {
				return and3(pattern(x, y), entryColor(x, y))
			}
			return old
		}
	}
	fallback := func(name string, style, hatch byte) drawCase {
		return drawCase{
			name: name, w: 4, h: 4, setup: entry,
			order: mem3Blt(0, 0, 3, 3, 0, 0, 0xc0, style, hatch, 0, 0),
			want:  merged(func(_, _ int) rgb { return fore }), update: [4]int{0, 0, 3, 3},
		}
	}
	runDrawCases(t, []drawCase{{
		name: "SRCCOPY", w: 4, h: 4, setup: entry, order: mem3Blt(1, 1, 3, 3, 1, 1, 0xcc, 0, 0, 0, 0),
		want: func(x, y int, old rgb) rgb {
			if inRect(x, y, 1, 1, 2, 2) {
				return entryColor(x, y)
			}
			return old
		},
		update: [4]int{1, 1, 2, 2},
	}, {
		name: "pattern clipped", w: 4, h: 4, setup: entry, order: mem3Blt(-1, 0, 4, 3, -1, 0, 0xc0, 3, 0x80, 1, 0),
		// Extra and hatch form the anti-diagonal from the top right.
		want: merged(func(x, y int) rgb {
			if (x-1)&7+y == 7 {
				return back
			}
			return fore
		}),
		update: [4]int{0, 0, 3, 3},
	}, {
		name: "cached color", w: 4, h: 4,
		setup: func(f *drawFixture) { entry(f); f.colorBrush(3) },
		order: mem3Blt(0, 0, 3, 3, 0, 0, 0xc0, 0x80, 3, 1, 2),
		want:  merged(func(x, y int) rgb { return brushAt(x, y, 1, 2) }), update: [4]int{0, 0, 3, 3},
	}, {
		name: "cached mono", w: 4, h: 4,
		setup: func(f *drawFixture) { entry(f); monoBrush(f) },
		order: mem3Blt(0, 0, 3, 3, 0, 0, 0xc0, 0x80, 5, 2, 1),
		want:  merged(diagonal(2, 1)), update: [4]int{0, 0, 3, 3},
	}, {
		name: "hatched", w: 4, h: 4, setup: entry, order: mem3Blt(0, 0, 3, 3, 0, 0, 0xc0, 2, 0, 0, 6),
		// HS_HORIZONTAL sets row 3.
		want: merged(func(_, y int) rgb {
			if (y-6)&7 == 3 {
				return back
			}
			return fore
		}),
		update: [4]int{0, 0, 3, 3},
	},
		fallback("solid", 0, 0), fallback("hollow", 1, 0), fallback("unknown hatch", 2, 6),
		fallback("missing brush", 0x80, 9), fallback("unknown style", 4, 0),
	})
}

// fastGlyph sets a FastGlyph that draws cached glyph 3 at (x, y) with
// the given text box and no opaque rectangle.
func fastGlyph(x, y int16, box textBox) func(*orders.DecoderState) byte {
	return func(s *orders.DecoderState) byte {
		s.FastGlyph = orders.FastIndexState{
			BackColor: wireFore, X: x, Y: y, VarLen: 1, VarBytes: [256]byte{3},
			BkLeft: box[0], BkTop: box[1], BkRight: box[2], BkBottom: box[3],
		}
		return orders.OrderFastGlyph
	}
}

// textBox is a text box as left, top, right and bottom.
type textBox = [4]int16

// glyph stores a glyph whose set bits are given by rows of one byte.
func glyph(rows ...byte) func(*drawFixture) {
	return func(f *drawFixture) {
		f.c.glyphCache.Set(0, 3, &orders.CachedGlyph{CX: 3, CY: uint16(len(rows)), Data: rows})
	}
}

// TestDrawTile checks opaque rectangles and text that the order bounds
// or the screen edges cut, keeping pixels the text leaves transparent.
func TestDrawTile(t *testing.T) {
	opaque := func(left, top, w, h int16) func(*orders.DecoderState) byte {
		return func(s *orders.DecoderState) byte {
			s.OpaqueRect = orders.OpaqueRectState{Left: left, Top: top, Width: w, Height: h, ColorR: 0x40, ColorG: 0x50, ColorB: 0x60}
			return orders.OrderOpaqueRect
		}
	}
	at := func(points ...[2]int) func(x, y int, old rgb) rgb {
		return func(x, y int, old rgb) rgb {
			if slices.Contains(points, [2]int{x, y}) {
				return fore
			}
			return old
		}
	}
	runDrawCases(t, []drawCase{{
		name: "opaque bounded", w: 4, h: 3, order: opaque(0, 0, 4, 3),
		bounds: &orders.Bounds{Left: 1, Top: 1, Right: 2, Bottom: 1},
		want:   at([2]int{1, 1}, [2]int{2, 1}), update: [4]int{1, 1, 2, 1},
	}, {
		name: "opaque off screen", w: 4, h: 3, order: opaque(-1, 1, 3, 3),
		want:   at([2]int{0, 1}, [2]int{1, 1}, [2]int{0, 2}, [2]int{1, 2}),
		update: [4]int{0, 1, 2, 2},
	}, {
		name: "opaque below the screen", w: 4, h: 3, order: opaque(1, 2, 2, 3),
		want: at([2]int{1, 2}, [2]int{2, 2}), update: [4]int{1, 2, 2, 1},
	}, {
		name: "opaque right of the screen", w: 4, h: 3, order: opaque(3, 0, 3, 2),
		want: at([2]int{3, 0}, [2]int{3, 1}), update: [4]int{3, 0, 1, 2},
	}, {
		name: "text", w: 4, h: 3, setup: glyph(0xa0, 0x40),
		order: fastGlyph(1, 1, textBox{0, 1, 4, 3}),
		want:  at([2]int{1, 1}, [2]int{3, 1}, [2]int{2, 2}), update: [4]int{0, 1, 4, 2},
	}, {
		name: "text bounded", w: 4, h: 3, setup: glyph(0xa0, 0x40, 0xa0),
		order:  fastGlyph(1, 0, textBox{0, 0, 4, 3}),
		bounds: &orders.Bounds{Left: 2, Top: 0, Right: 3, Bottom: 1},
		want:   at([2]int{3, 0}, [2]int{2, 1}), update: [4]int{2, 0, 2, 2},
	}, {
		name: "text left of the screen", w: 4, h: 3, setup: glyph(0x80, 0x40),
		order: fastGlyph(-1, 0, textBox{-1, 0, 1, 2}),
		want:  at([2]int{0, 1}), update: [4]int{0, 0, 1, 2},
	}, {
		name: "text below the screen", w: 4, h: 3, setup: glyph(0x40, 0x80, 0x20),
		order: fastGlyph(1, 1, textBox{1, 1, 4, 4}),
		want:  at([2]int{2, 1}, [2]int{1, 2}), update: [4]int{1, 1, 3, 2},
	}, {
		name: "text without a box", w: 4, h: 3, setup: glyph(0x80, 0x40),
		order: fastGlyph(1, 1, textBox{}),
		want:  at([2]int{1, 1}, [2]int{2, 2}), update: [4]int{1, 1, 3, 2},
	}, {
		name: "text without a box off screen", w: 4, h: 3, setup: glyph(0x80, 0x40),
		order: fastGlyph(6, 5, textBox{}), want: unchanged,
	}})
}

// TestDrawWithoutFramebuffer checks that primary orders before the
// session's framebuffer exists draw nothing.
func TestDrawWithoutFramebuffer(t *testing.T) {
	var updates int
	c := &Client{logPdu: discardLogger}
	c.OnBitmap(func(*BitmapUpdate) { updates++ })
	state := orders.InitialState()
	state.DstBlt = orders.DstBltState{Width: 2, Height: 2, Rop: 0x55}
	c.executeOrder(&state, &orders.Order{Type: orders.OrderDstBlt})
	if updates != 0 {
		t.Fatalf("%d updates without a framebuffer", updates)
	}
}

// TestDrawWithoutCallback draws as the client does before a viewer sets
// its bitmap callback: bitmap updates at 16 and 8 bpp and an OpaqueRect
// reach the framebuffer, and text whose glyph or fragment arrived before
// the callback draws the same ink as text whose callback came first.
func TestDrawWithoutCallback(t *testing.T) {
	t.Run("bitmaps", func(t *testing.T) {
		for _, bc := range []bitmapCase{
			{name: "16 bpp", bpp: 16, w: 4, h: 3, left: 1, top: 0, dw: 3, dh: 2},
			{name: "8 bpp", bpp: 8, w: 3, h: 2, padded: true, left: 1, top: 2, dw: 3, dh: 2},
		} {
			f := newBitmapFixture(t)
			f.c.OnBitmap(nil)
			f.c.processBitmapRects([]pdu.BitmapData{{
				DestLeft: uint16(bc.left), DestTop: uint16(bc.top),
				DestRight: uint16(bc.left + bc.dw - 1), DestBottom: uint16(bc.top + bc.dh - 1),
				Width: uint16(bc.w), Height: uint16(bc.h), BitsPerPixel: uint16(bc.bpp),
				Data: uncompressedBitmap(bc.bpp, bc.w, bc.h, bc.padded),
			}})
			f.expect(func(x, y int, old rgb) rgb {
				if inRect(x, y, bc.left, bc.top, bc.dw, bc.dh) {
					return depthPixel(bc.bpp, x-bc.left, y-bc.top).color
				}
				return old
			})
		}
	})
	t.Run("order", func(t *testing.T) {
		f := newDrawFixture(t, 4, 4)
		f.c.OnBitmap(nil)
		s := orders.InitialState()
		s.OpaqueRect = orders.OpaqueRectState{Left: 1, Top: 1, Width: 2, Height: 2, ColorR: 0x40, ColorG: 0x50, ColorB: 0x60}
		f.draw(orders.OrderOpaqueRect, nil, &s)
		f.expect(func(x, y int, old rgb) rgb {
			if inRect(x, y, 1, 1, 2, 2) {
				return fore
			}
			return old
		})
	})
	t.Run("glyph", func(t *testing.T) {
		// A FastGlyph order with its glyph inline, stored as glyph 42 of
		// cache 2: ink (1,2,3) on (9,8,7).
		inline := []byte{
			9, 24, 0xff, 0x7f, 2, 0, 1, 1, 2, 3, 9, 8, 7,
			0, 0, 0, 0, 2, 0, 1, 0,
			0, 0, 15, 0, 0, 0, 0, 0x80,
			0, 0, 0, 0, 11, 42, 0, 0, 1, 1, 0x80, 0, 0, 0, 65, 0,
		}
		for _, early := range []bool{true, false} {
			f := newDrawFixture(t, 2, 1)
			f.c.logFp = discardLogger
			if !early {
				f.c.OnBitmap(nil)
			}
			f.c.handleOrders(append([]byte{1, 0}, inline...), true)
			f.c.OnBitmap(func(*BitmapUpdate) {})
			// Move to x=1 and draw the same glyph by its index alone.
			f.c.handleUpdatePDU([]byte{0, 0, 0, 0, 1, 0, 0, 0, 1, 0, 0x50, 1, 0, 1, 42})
			if got := f.pixel(1, 0); got != [4]byte{1, 2, 3, 255} {
				t.Errorf("callback set first %t: the glyph drawn again gave %v, want the ink (1,2,3)", early, got)
			}
		}
	})
	t.Run("fragment", func(t *testing.T) {
		for _, early := range []bool{true, false} {
			f := newDrawFixture(t, 3, 1)
			glyph(0x80)(f)
			if !early {
				f.c.OnBitmap(nil)
			}
			// Glyph 3, then ADD fragment 5 of its two bytes.
			s := orders.InitialState()
			s.GlyphIndex = orders.GlyphIndexState{FlAccel: 3, FOpRedundant: 1, BackColor: wireFore, BkRight: 3, BkBottom: 1,
				VarLen: 5, VarBytes: [256]byte{3, 0, 0xff, 5, 2}}
			f.draw(orders.OrderGlyphIndex, nil, &s)
			updates := 0
			f.c.OnBitmap(func(*BitmapUpdate) { updates++ })
			// USE fragment 5 at x=1.
			s.GlyphIndex.X = 1
			s.GlyphIndex.VarLen = byte(copy(s.GlyphIndex.VarBytes[:], []byte{0xfe, 5, 0}))
			f.draw(orders.OrderGlyphIndex, nil, &s)
			if got := f.pixel(1, 0); got != [4]byte{fore[0], fore[1], fore[2], 255} || updates != 1 {
				t.Errorf("callback set first %t: the fragment used again gave %v in %d updates, want the ink %v in one", early, got, updates, fore)
			}
		}
	})
}

// TestEllipseBrush checks the colors and origin a filled EllipseCB
// receives for the specification's pattern brush, and that a hollow
// brush draws nothing.
func TestEllipseBrush(t *testing.T) {
	ellipse := func(style byte) func(*orders.DecoderState) byte {
		return func(s *orders.DecoderState) byte {
			s.EllipseCB = orders.EllipseCBState{
				Right: 7, Bottom: 7, Rop2: 0x0d, FillMode: 1, ForeColor: wireFore, BackColor: wireBack,
				BrushOrgX: 1, BrushOrgY: 2, BrushStyle: style, BrushHatch: 0x01,
				BrushExtra: [7]byte{0x02, 0x04, 0x08, 0x10, 0x20, 0x40, 0x80},
			}
			return orders.OrderEllipseCB
		}
	}
	f := newDrawFixture(t, 8, 8)
	state := orders.InitialState()
	f.draw(ellipse(brushPattern)(&state), nil, &state)
	for _, pt := range [][2]int{{3, 4}, {4, 4}, {4, 5}, {2, 3}, {3, 3}} {
		want := diagonal(1, 2)(pt[0], pt[1])
		if got := f.pixel(pt[0], pt[1]); got != [4]byte{want[0], want[1], want[2], 0xff} {
			t.Fatalf("pixel %v = %v, want %v", pt, got, want)
		}
	}
	f.expectUpdate([4]int{0, 0, 8, 8})

	f = newDrawFixture(t, 8, 8)
	state = orders.InitialState()
	f.draw(ellipse(brushNull)(&state), nil, &state)
	f.expect(unchanged)
	f.expectUpdate([4]int{})
}

// TestPalettedBitmapEdge sends an 8 bpp bitmap that extends past the
// right edge. The update must cover only the visible pixel.
func TestPalettedBitmapEdge(t *testing.T) {
	f := newDrawFixture(t, 4, 1)
	f.c.logFp = discardLogger
	f.c.framebuf.Palette[7] = rgb{1, 2, 3}
	f.c.processBitmapRects([]pdu.BitmapData{{
		DestLeft: 3, DestRight: 4, Width: 2, Height: 1, BitsPerPixel: 8, Data: []byte{7, 9},
	}})
	f.expect(func(x, _ int, old rgb) rgb {
		if x == 3 {
			return rgb{1, 2, 3}
		}
		return old
	})
	f.expectUpdate([4]int{3, 0, 1, 1})
}

// benchmarkOrder draws one order repeatedly on a 512×512 framebuffer.
func benchmarkOrder(b *testing.B, setup func(*drawFixture), order func(*orders.DecoderState) byte) {
	b.Helper()
	f := newDrawFixture(b, 512, 512)
	f.c.OnBitmap(func(*BitmapUpdate) {})
	if setup != nil {
		setup(f)
	}
	state := orders.InitialState()
	typ := order(&state)
	ord := orders.Order{Type: typ}
	b.ReportAllocs()
	for b.Loop() {
		f.c.executeOrder(&state, &ord)
	}
}

// BenchmarkDrawOrders measures common raster operations on 256×256
// rectangles and a 64×64 cached bitmap.
func BenchmarkDrawOrders(b *testing.B) {
	entry := func(f *drawFixture) { f.cacheEntry(64, 64); monoBrush(f) }
	for _, bc := range []struct {
		name  string
		setup func(*drawFixture)
		order func(*orders.DecoderState) byte
	}{
		{"DstBlt/DSTINVERT", nil, func(s *orders.DecoderState) byte {
			s.DstBlt = orders.DstBltState{Width: 256, Height: 256, Rop: 0x55}
			return orders.OrderDstBlt
		}},
		{"PatBlt/solid-PATCOPY", nil, patBlt(0, 0, 256, 256, 0xf0, 0, 0, 0, 0)},
		{"PatBlt/mono-PATCOPY", monoBrush, patBlt(0, 0, 256, 256, 0xf0, 0x80, 5, 0, 0)},
		{"PatBlt/mono-PATINVERT", monoBrush, patBlt(0, 0, 256, 256, 0x5a, 0x80, 5, 0, 0)},
		{"ScrBlt/SRCCOPY", nil, scrBlt(1, 1, 256, 256, 0, 0, 0xcc)},
		{"ScrBlt/SRCINVERT", nil, scrBlt(1, 1, 256, 256, 0, 0, 0x66)},
		{"MemBlt/SRCCOPY", entry, memBlt(0, 0, 64, 64, 0, 0, 0xcc)},
		{"Mem3Blt/mono-MERGECOPY", entry, mem3Blt(0, 0, 64, 64, 0, 0, 0xc0, 0x80, 5, 0, 0)},
		{"OpaqueRect", nil, func(s *orders.DecoderState) byte {
			s.OpaqueRect = orders.OpaqueRectState{Width: 256, Height: 256, ColorR: 1}
			return orders.OrderOpaqueRect
		}},
	} {
		b.Run(bc.name, func(b *testing.B) { benchmarkOrder(b, bc.setup, bc.order) })
	}
}
