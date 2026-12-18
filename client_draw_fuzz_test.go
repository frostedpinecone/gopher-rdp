package rdp

import (
	"image"
	"testing"

	"github.com/frostedpinecone/gopher-rdp/protocol/orders"
)

// rop3 evaluates a ternary raster operation bit by bit: bit (p<<2 |
// s<<1 | d) of rop is the result for those input bits.
func rop3(rop, p, s, d byte) byte {
	var out byte
	for bit := range 8 {
		i := (p>>bit&1)<<2 | (s>>bit&1)<<1 | d>>bit&1
		out |= (rop >> i & 1) << bit
	}
	return out
}

// blitModel predicts a raster order pixel by pixel. source reports the
// source pixel for a screen position, or false where none exists.
type blitModel struct {
	pattern func(x, y int) rgb
	source  func(x, y int) (rgb, bool)
	opaque  bool
}

// white is the operand of orders without a brush or source.
func white(_, _ int) rgb { return rgb{0xff, 0xff, 0xff} }

// noSource reads white everywhere.
func noSource(_, _ int) (rgb, bool) { return white(0, 0), true }

// imageSource reads a w×h image placed at an offset from the screen.
func imageSource(color func(x, y int) rgb, w, h, dx, dy int) func(x, y int) (rgb, bool) {
	return func(x, y int) (rgb, bool) {
		sx, sy := x+dx, y+dy
		if sx < 0 || sy < 0 || sx >= w || sy >= h {
			return rgb{}, false
		}
		return color(sx, sy), true
	}
}

// fuzzOrder sets one of six orders from the fuzzer's fields and returns
// its type with a model of its effect. kind selects DstBlt, PatBlt with
// a color brush, ScrBlt, MemBlt, Mem3Blt with a monochrome brush or
// OpaqueRect.
func fuzzOrder(s *orders.DecoderState, kind, rop byte, orgX, orgY uint8, left, top, w, h, sx, sy int16) (byte, blitModel) {
	dx, dy := int(sx)-int(left), int(sy)-int(top)
	m := blitModel{pattern: white, source: noSource}
	switch kind % 6 {
	case 0:
		s.DstBlt = orders.DstBltState{Left: left, Top: top, Width: w, Height: h, Rop: rop}
		return orders.OrderDstBlt, m
	case 1:
		s.PatBlt = orders.PatBltState{Left: left, Top: top, Width: w, Height: h, Rop: rop,
			BrushStyle: 0x80, BrushHatch: 3, BrushOrgX: orgX, BrushOrgY: orgY}
		m.pattern = func(x, y int) rgb { return brushAt(x, y, int(orgX), int(orgY)) }
		return orders.OrderPatBlt, m
	case 2:
		s.ScrBlt = orders.ScrBltState{Left: left, Top: top, Width: w, Height: h, Rop: rop, SrcLeft: sx, SrcTop: sy}
		m.source = imageSource(startColor, 12, 10, dx, dy)
		return orders.OrderScrBlt, m
	case 3:
		s.MemBlt = orders.MemBltState{CacheIndex: 1, Left: left, Top: top, Width: w, Height: h, Rop: rop, SrcLeft: sx, SrcTop: sy}
		m.source = imageSource(entryColor, 5, 4, dx, dy)
		return orders.OrderMemBlt, m
	case 4:
		s.Mem3Blt = orders.Mem3BltState{CacheIndex: 1, Left: left, Top: top, Width: w, Height: h, Rop: rop,
			SrcLeft: sx, SrcTop: sy, ForeColor: wireFore, BackColor: wireBack,
			BrushStyle: 0x80, BrushHatch: 5, BrushOrgX: orgX, BrushOrgY: orgY}
		m.pattern = diagonal(int(orgX), int(orgY))
		m.source = imageSource(entryColor, 5, 4, dx, dy)
		return orders.OrderMem3Blt, m
	default:
		s.OpaqueRect = orders.OpaqueRectState{Left: left, Top: top, Width: w, Height: h, ColorR: 0x40, ColorG: 0x50, ColorB: 0x60}
		m.opaque = true
		return orders.OrderOpaqueRect, m
	}
}

// FuzzBlit compares raster orders on a 12×10 screen with a per-pixel
// model. The drawn area is the order's rectangle within the screen,
// the bounds and the source; every other pixel keeps its color.
func FuzzBlit(f *testing.F) {
	f.Add(byte(2), byte(0xcc), byte(0x21), int8(1), int8(0), int8(5), int8(3), int8(-2), int8(1), false, int8(0), int8(0), int8(0), int8(0))
	f.Add(byte(4), byte(0xb8), byte(0x13), int8(-1), int8(2), int8(6), int8(9), int8(-3), int8(-1), true, int8(0), int8(3), int8(4), int8(20))
	f.Add(byte(1), byte(0x5a), byte(0x75), int8(3), int8(-4), int8(12), int8(12), int8(0), int8(0), true, int8(5), int8(0), int8(2), int8(9))
	f.Add(byte(5), byte(0), byte(0), int8(-2), int8(8), int8(20), int8(5), int8(0), int8(0), false, int8(0), int8(0), int8(0), int8(0))
	f.Add(byte(3), byte(0x66), byte(0), int8(10), int8(8), int8(5), int8(5), int8(1), int8(2), false, int8(0), int8(0), int8(0), int8(0))
	f.Fuzz(func(t *testing.T, kind, rop, org byte, left, top, w, h, sx, sy int8, bounded bool, bl, bt, br, bb int8) {
		fx := newDrawFixture(t, 12, 10)
		fx.cacheEntry(5, 4)
		fx.colorBrush(3)
		monoBrush(fx)
		state := orders.InitialState()
		typ, m := fuzzOrder(&state, kind, rop, org&15, org>>4,
			int16(left), int16(top), int16(w), int16(h), int16(sx), int16(sy))
		area := image.Rectangle{Min: image.Pt(int(left), int(top)), Max: image.Pt(int(left)+int(w), int(top)+int(h))}
		area = area.Intersect(image.Rect(0, 0, 12, 10))
		var bounds *orders.Bounds
		if bounded {
			bounds = &orders.Bounds{Left: int16(bl), Top: int16(bt), Right: int16(br), Bottom: int16(bb)}
			area = area.Intersect(image.Rectangle{Min: image.Pt(int(bl), int(bt)), Max: image.Pt(int(br)+1, int(bb)+1)})
		}
		drawn := image.Rectangle{}
		for y := area.Min.Y; y < area.Max.Y; y++ {
			for x := area.Min.X; x < area.Max.X; x++ {
				if _, ok := m.source(x, y); ok {
					drawn = drawn.Union(image.Rect(x, y, x+1, y+1))
				}
			}
		}
		fx.draw(typ, bounds, &state)
		fx.expect(func(x, y int, old rgb) rgb {
			src, ok := m.source(x, y)
			if !image.Pt(x, y).In(area) || !ok {
				return old
			}
			if m.opaque {
				return fore
			}
			p := m.pattern(x, y)
			return rgb{rop3(rop, p[0], src[0], old[0]), rop3(rop, p[1], src[1], old[1]), rop3(rop, p[2], src[2], old[2])}
		})
		fx.expectUpdate([4]int{drawn.Min.X, drawn.Min.Y, drawn.Dx(), drawn.Dy()})
	})
}
