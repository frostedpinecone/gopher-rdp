package rdp

import (
	"slices"

	"github.com/frostedpinecone/gopher-rdp/protocol/orders"
)

// Ternary raster operations with fast paths (MS-RDPEGDI 2.2.2.2.1.1.1.7).
const (
	ropBlackness = 0x00 // every channel 0
	ropSrcCopy   = 0xcc // the source
	ropPatCopy   = 0xf0 // the pattern
	ropWhiteness = 0xff // every channel 0xff
)

// Brush styles of primary drawing orders (MS-RDPEGDI 2.2.2.2.1.1.2.3).
const (
	brushSolid   = 0x00 // the foreground color
	brushNull    = 0x01 // hollow
	brushHatched = 0x02 // one of [orders.HatchPatterns]
	brushPattern = 0x03 // eight rows in BrushHatch and BrushExtra
	brushCached  = 0x80 // flag: BrushHatch selects a cached brush
)

// whitePattern is the pattern operand of orders that have no brush.
var whitePattern = solidPattern([3]byte{0xff, 0xff, 0xff})

// bltRect places a rectangle on the screen and, at the same size, in a
// source image.
type bltRect struct {
	dstX, dstY int
	srcX, srcY int
	w, h       int
}

// clipSpan trims one axis to [lo, hi) and moves the paired coordinate
// as far as the start moves.
func clipSpan(pos, paired, size *int, lo, hi int) {
	if d := lo - *pos; d > 0 {
		*pos = lo
		*paired += d
		*size -= d
	}
	*size = min(*size, hi-*pos)
}

// clipBlt trims r to a srcW×srcH source, the framebuffer and, for a
// bounded order, its bounds, whose right and bottom edges are inclusive
// (MS-RDPEGDI 2.2.2.2.1.1.2). Orders without a source pass the size of
// r itself. clipBlt reports whether any pixel remains.
func (c *Client) clipBlt(r *bltRect, srcW, srcH int) bool {
	clipSpan(&r.srcX, &r.dstX, &r.w, 0, srcW)
	clipSpan(&r.srcY, &r.dstY, &r.h, 0, srcH)
	clipSpan(&r.dstX, &r.srcX, &r.w, 0, c.framebuf.Width)
	clipSpan(&r.dstY, &r.srcY, &r.h, 0, c.framebuf.Height)
	if c.clipActive {
		clipSpan(&r.dstX, &r.srcX, &r.w, c.clipLeft, c.clipRight+1)
		clipSpan(&r.dstY, &r.srcY, &r.h, c.clipTop, c.clipBottom+1)
	}
	return r.w > 0 && r.h > 0
}

// rasterImage is a bottom-up RGBA image.
type rasterImage struct {
	pix           []byte
	width, height int
}

// frameImage returns the framebuffer as a rasterImage.
func (c *Client) frameImage() rasterImage {
	return rasterImage{c.framebuf.Pixels, c.framebuf.Width, c.framebuf.Height}
}

// row returns n pixels of top-down row y, starting at column x.
func (m rasterImage) row(x, y, n int) []byte {
	off := ((m.height-1-y)*m.width + x) * 4
	return m.pix[off : off+n*4]
}

// brush is the pattern of a brush before its colors are known: set
// bits of mono select the background color, or color holds RGBA pixels.
type brush struct {
	mono    [8]byte
	color   [256]byte
	isColor bool
}

// patternBits orders the rows of a BS_PATTERN brush from the top.
// BrushHatch holds the bottom row and BrushExtra the rows above it,
// penultimate row first (MS-RDPEGDI 2.2.2.2.1.1.2.3).
func patternBits(hatch byte, extra *[7]byte) [8]byte {
	var bits [8]byte
	bits[7] = hatch
	for i, b := range extra {
		bits[6-i] = b
	}
	return bits
}

// lookupBrush resolves a hatched, pattern or cached brush. It reports
// false for other styles, an unknown hatch and a missing cached brush,
// returning a brush without set bits.
func (c *Client) lookupBrush(style, hatch byte, extra *[7]byte) (brush, bool) {
	switch {
	case style&brushCached != 0:
		if cached := c.brushCache.Get(hatch); cached != nil {
			return brush{mono: cached.MonoData, color: cached.Data, isColor: !cached.Mono}, true
		}
	case style == brushPattern:
		return brush{mono: patternBits(hatch, extra)}, true
	case style == brushHatched && int(hatch) < len(orders.HatchPatterns):
		return brush{mono: orders.HatchPatterns[hatch]}, true
	}
	return brush{}, false
}

// resolveBrush resolves the brush of PatBlt, PolygonCB and EllipseCB.
// A brush without a pattern has every bit set, which draws only the
// background color.
func (c *Client) resolveBrush(style, hatch byte, extra *[7]byte) brush {
	b, ok := c.lookupBrush(style, hatch, extra)
	if !ok {
		b.mono = [8]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	}
	return b
}

// color decodes an order color for the session's color depth.
func (c *Client) color(v uint32) [3]byte {
	r, g, b := orders.ColourToRGBA(v, c.serverBpp, c.palette())
	return [3]byte{r, g, b}
}

// pattern is an 8×8 RGBA brush aligned to the screen: screen pixel
// (x, y) uses column (x-orgX) mod 8 of row (y-orgY) mod 8.
type pattern struct {
	rows       [8][32]byte
	orgX, orgY int
}

// solidPattern returns a pattern of one color.
func solidPattern(c [3]byte) pattern {
	var p pattern
	for y := range p.rows {
		for x := 0; x < 32; x += 4 {
			copy(p.rows[y][x:], c[:])
		}
	}
	return p
}

// newPattern colors a brush at a screen origin. Set monochrome bits
// use bg and clear bits fg, as in GDI.
func newPattern(b *brush, fg, bg [3]byte, orgX, orgY byte) pattern {
	p := pattern{orgX: int(orgX), orgY: int(orgY)}
	for y, bits := range b.mono {
		if b.isColor {
			copy(p.rows[y][:], b.color[y*32:])
			continue
		}
		for x := range 8 {
			c := fg
			if bits&(0x80>>x) != 0 {
				c = bg
			}
			copy(p.rows[y][x*4:], c[:])
		}
	}
	return p
}

// blit draws r on the framebuffer with a ternary raster operation on
// the pattern p, the source image and the destination, and sends the
// result to the display. A nil source reads as white.
func (c *Client) blit(r *bltRect, rop byte, p *pattern, src *rasterImage) {
	if rop == ropBlackness || rop == ropWhiteness {
		solid := solidPattern([3]byte{rop, rop, rop})
		p, rop = &solid, ropPatCopy
	}
	frame := c.frameImage()
	stride := r.w * 4
	c.glyphRenderBuf = slices.Grow(c.glyphRenderBuf[:0], stride*r.h)[:stride*r.h]
	for i := range r.h {
		y := r.dstY + i
		dst := frame.row(r.dstX, y, r.w)
		var s []byte
		if src != nil {
			s = src.row(r.srcX, r.srcY+i, r.w)
		}
		ropRow(rop, dst, s, &p.rows[(y-p.orgY)&7], r.dstX-p.orgX)
		copy(c.glyphRenderBuf[(r.h-1-i)*stride:], dst)
	}
	c.emitPixels(r.dstX, r.dstY, r.w, r.h, c.glyphRenderBuf)
}

// ropRow applies rop to one framebuffer row and makes it opaque. pat
// is the pattern row and phase the pattern column of the first pixel.
// A nil src reads as white; SRCCOPY copies the source's alpha.
func ropRow(rop byte, dst, src []byte, pat *[32]byte, phase int) {
	if rop == ropSrcCopy && src != nil {
		copy(dst, src)
		return
	}
	for px := range len(dst) / 4 {
		i, k := px*4, ((phase+px)&7)*4
		if rop == ropPatCopy {
			dst[i], dst[i+1], dst[i+2], dst[i+3] = pat[k], pat[k+1], pat[k+2], 0xff
			continue
		}
		s0, s1, s2 := byte(0xff), byte(0xff), byte(0xff)
		if src != nil {
			s0, s1, s2 = src[i], src[i+1], src[i+2]
		}
		dst[i] = orders.ApplyROP3(rop, pat[k], s0, dst[i])
		dst[i+1] = orders.ApplyROP3(rop, pat[k+1], s1, dst[i+1])
		dst[i+2] = orders.ApplyROP3(rop, pat[k+2], s2, dst[i+2])
		dst[i+3] = 0xff
	}
}

// drawTile clips a bottom-up tile to the screen and the order's bounds,
// draws it and sends the visible part to the display. Text keeps the
// framebuffer where the tile's alpha is zero.
func (c *Client) drawTile(pixels []byte, x, y, w, h int, text bool) {
	r := bltRect{dstX: x, dstY: y, w: w, h: h}
	if !c.clipBlt(&r, w, h) {
		return
	}
	tile, frame := rasterImage{pixels, w, h}, c.frameImage()
	for i := range r.h {
		src := tile.row(r.srcX, r.srcY+i, r.w)
		dst := frame.row(r.dstX, r.dstY+i, r.w)
		if !text {
			copy(dst, src)
			continue
		}
		for k := 0; k < len(src); k += 4 {
			if src[k+3] != 0 {
				copy(dst[k:k+4], src[k:k+4])
			}
		}
	}
	if text || r.w != w || r.h != h {
		c.emitDirtyRect(r.dstX, r.dstY, r.w, r.h)
		return
	}
	c.emitPixels(x, y, w, h, pixels)
}

// emitPixels sends a bottom-up RGBA rectangle to the display.
func (c *Client) emitPixels(x, y, w, h int, pixels []byte) {
	if fn := c.loadOnBitmap(); fn != nil {
		fn(&BitmapUpdate{X: x, Y: y, Width: w, Height: h, BitsPerPixel: 32, Data: pixels})
	}
}

// emitDirtyRect sends the framebuffer's pixels in a rectangle, clipped
// to the screen, to the display.
func (c *Client) emitDirtyRect(x, y, w, h int) {
	x, y, w, h = c.framebuf.clipRect(x, y, w, h)
	if w <= 0 || h <= 0 {
		return
	}
	need := w * h * 4
	c.scrBltBuf = slices.Grow(c.scrBltBuf[:0], need)[:need]
	c.framebuf.ReadRect(c.scrBltBuf, x, y, w, h)
	c.emitPixels(x, y, w, h, c.scrBltBuf)
}
