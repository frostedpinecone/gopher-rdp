package orders

import (
	"encoding/binary"
	"image"

	"github.com/frostedpinecone/gopher-rdp/protocol/internal/bitmap"
)

// RenderOpaqueRect returns a solid bottom-up RGBA tile. The session
// depth determines how to interpret the three transmitted color bytes.
func RenderOpaqueRect(buf []byte, s *OpaqueRectState, serverBpp int, pal *[256][3]byte) (
	pixels []byte, x, y, w, h int, outBuf []byte) {
	w, h = int(s.Width), int(s.Height)
	n := bitmap.RGBABytes(w, h)
	if n == 0 {
		return nil, 0, 0, 0, 0, buf
	}
	buf = bitmap.Resize(buf, n)
	packed := uint32(s.ColorR) | uint32(s.ColorG)<<8 | uint32(s.ColorB)<<16
	r, g, b := ColourToRGBA(packed, serverBpp, pal)
	for i := 0; i < n; i += 4 {
		buf[i], buf[i+1], buf[i+2], buf[i+3] = r, g, b, 255
	}
	return buf, int(s.Left), int(s.Top), w, h, buf
}

// RenderGlyphIndex renders cached text into a reusable RGBA tile.
// Transparent pixels preserve the destination during compositing.
func RenderGlyphIndex(buf []byte, s *GlyphIndexState, cache *GlyphCache, serverBpp int, pal *[256][3]byte) (
	pixels []byte, x, y, w, h int, outBuf []byte) {
	return glyphText(s).tile(buf, cache, serverBpp, pal)
}

// RenderFastIndex renders a FastIndex order into a reusable RGBA tile.
func RenderFastIndex(buf []byte, s *FastIndexState, cache *GlyphCache, serverBpp int, pal *[256][3]byte) (
	pixels []byte, x, y, w, h int, outBuf []byte) {
	return fastText(s).tile(buf, cache, serverBpp, pal)
}

// RenderFastGlyph caches an optional inline bitmap and draws one glyph.
func RenderFastGlyph(buf []byte, s *FastIndexState, cache *GlyphCache, serverBpp int, pal *[256][3]byte) (
	pixels []byte, x, y, w, h int, outBuf []byte) {
	return fastGlyph(s, cache).tile(buf, cache, serverBpp, pal)
}

// RenderGlyphIndexFB draws cached text directly on the framebuffer.
func RenderGlyphIndexFB(fb []byte, fbW, fbH int, s *GlyphIndexState, cache *GlyphCache, serverBpp int, pal *[256][3]byte) (
	x, y, w, h int) {
	return glyphText(s).frame(fb, fbW, fbH, cache, serverBpp, pal)
}

// RenderFastIndexFB draws a FastIndex order directly on the framebuffer.
func RenderFastIndexFB(fb []byte, fbW, fbH int, s *FastIndexState, cache *GlyphCache, serverBpp int, pal *[256][3]byte) (
	x, y, w, h int) {
	return fastText(s).frame(fb, fbW, fbH, cache, serverBpp, pal)
}

// RenderFastGlyphFB draws a single glyph directly on the framebuffer.
func RenderFastGlyphFB(fb []byte, fbW, fbH int, s *FastIndexState, cache *GlyphCache, serverBpp int, pal *[256][3]byte) (
	x, y, w, h int) {
	return fastGlyph(s, cache).frame(fb, fbW, fbH, cache, serverBpp, pal)
}

// textOrder resolves omitted edges and origin sentinels without changing
// the wire values saved for subsequent orders. BackColor is the text ink.
type textOrder struct {
	box, opaque     image.Rectangle
	pos             image.Point
	ink, paper      uint32
	id, flags, step byte
	data            []byte
	single          bool
}

// glyphText keeps the background transparent for a redundant rectangle.
func glyphText(s *GlyphIndexState) textOrder {
	t := textOrder{
		box: image.Rectangle{Min: image.Pt(int(s.BkLeft), int(s.BkTop)), Max: image.Pt(int(s.BkRight), int(s.BkBottom))},
		pos: image.Pt(int(s.X), int(s.Y)),
		ink: s.BackColor, paper: s.ForeColor, id: s.CacheID, flags: s.FlAccel, step: s.UlCharInc,
		data: s.VarBytes[:s.VarLen],
	}
	if s.FOpRedundant == 0 {
		t.opaque = image.Rectangle{Min: image.Pt(int(s.OpLeft), int(s.OpTop)), Max: image.Pt(int(s.OpRight), int(s.OpBottom))}
	}
	return t
}

// fastText interprets both origin sentinels and the two opaque rectangle
// encodings shared by FastIndex and FastGlyph.
func fastText(s *FastIndexState) textOrder {
	t := textOrder{
		box:    image.Rectangle{Min: image.Pt(int(s.BkLeft), int(s.BkTop)), Max: image.Pt(int(s.BkRight), int(s.BkBottom))},
		opaque: image.Rectangle{Min: image.Pt(int(s.OpLeft), int(s.OpTop)), Max: image.Pt(int(s.OpRight), int(s.OpBottom))},
		pos:    image.Pt(int(s.X), int(s.Y)),
		ink:    s.BackColor, paper: s.ForeColor, id: s.CacheID, flags: byte(s.FDrawing >> 8), step: byte(s.FDrawing & 0xff),
		data: s.VarBytes[:s.VarLen],
	}
	if s.X == -32768 {
		t.pos.X = t.box.Min.X
	}
	if s.Y == -32768 {
		t.pos.Y = t.box.Min.Y
	}
	if s.OpBottom == -32768 {
		switch s.OpTop & 15 {
		case 15:
			t.opaque = t.box
		case 13:
			t.opaque = t.box
			t.opaque.Max.X = int(s.OpRight)
		default:
			t.opaque = image.Rectangle{}
		}
	}
	return t
}

// fastGlyph accepts a cache index alone or a complete Revision 2 glyph.
// A rejected replacement must never draw the previous cache entry.
func fastGlyph(s *FastIndexState, cache *GlyphCache) textOrder {
	t := fastText(s)
	if len(t.data) == 0 || t.id >= 10 || t.data[0] >= 254 {
		return textOrder{}
	}
	if len(t.data) > 1 {
		glyph, ok := inlineGlyph(t.data[1:])
		if !ok {
			return textOrder{}
		}
		cache.Set(t.id, t.data[0], &glyph)
		t.data = t.data[:1]
	}
	t.single = true
	return t
}

// inlineGlyph reads variable-width geometry, top-down rows padded to
// four bytes in total, then two bytes reserved for a Unicode character.
func inlineGlyph(data []byte) (CachedGlyph, bool) {
	x, off := glyphOffset(data, 0)
	y, off := glyphOffset(data, off)
	w, off := readVar2(data, off)
	h, off := readVar2(data, off)
	n := (int(w) + 7) / 8 * int(h)
	padded := (n + 3) &^ 3
	if off < 0 || len(data)-off != padded+2 {
		return CachedGlyph{}, false
	}
	return CachedGlyph{X: x, Y: y, CX: w, CY: h, Data: data[off : off+n]}, true
}

// glyphOffset uses sign and magnitude, unlike a point list delta.
func glyphOffset(data []byte, off int) (int16, int) {
	if off < 0 || off >= len(data) {
		return 0, -1
	}
	b := data[off]
	off++
	v := int16(b & 0x3f)
	if b&0x80 != 0 {
		if off >= len(data) {
			return 0, -1
		}
		v = v<<8 | int16(data[off])
		off++
	}
	if b&0x40 != 0 {
		v = -v
	}
	return v, off
}

// tile covers the text box and any opaque background in screen space.
func (t textOrder) tile(buf []byte, cache *GlyphCache, depth int, pal *[256][3]byte) ([]byte, int, int, int, int, []byte) {
	box := t.box.Union(t.opaque)
	n := bitmap.RGBABytes(box.Dx(), box.Dy())
	if n == 0 {
		return nil, 0, 0, 0, 0, buf
	}
	buf = bitmap.Resize(buf, n)
	clear(buf)
	t.draw(buf, box, cache, depth, pal)
	return buf, box.Min.X, box.Min.Y, box.Dx(), box.Dy(), buf
}

// frame clips to the supplied framebuffer even for orders with no
// text box. It reports only the area touched by visible content.
func (t textOrder) frame(fb []byte, w, h int, cache *GlyphCache, depth int, pal *[256][3]byte) (int, int, int, int) {
	if !fitsFrame(fb, w, h) {
		return 0, 0, 0, 0
	}
	dirty := t.draw(fb, image.Rect(0, 0, w, h), cache, depth, pal)
	return dirty.Min.X, dirty.Min.Y, dirty.Dx(), dirty.Dy()
}

// glyphRun draws in screen coordinates. Bounds carry the tile origin
// or the dimensions of the complete bottom-up framebuffer.
type glyphRun struct {
	pixels          []byte
	bounds, dirty   image.Rectangle
	cache           *GlyphCache
	pos             image.Point
	id, flags, step byte
	r, g, b         byte
}

// draw uses the same clipping, background fill and glyph placement for
// both output paths. FastGlyph always contains exactly one cache index.
func (t textOrder) draw(dst []byte, bounds image.Rectangle, cache *GlyphCache, depth int, pal *[256][3]byte) image.Rectangle {
	run := glyphRun{pixels: dst, bounds: bounds, cache: cache, pos: t.pos, id: t.id, flags: t.flags, step: t.step}
	run.dirty = t.opaque.Intersect(bounds)
	if !run.dirty.Empty() {
		r, g, b := ColourToRGBA(t.paper, depth, pal)
		for y := run.dirty.Min.Y; y < run.dirty.Max.Y; y++ {
			start := ((bounds.Max.Y-1-y)*bounds.Dx() + run.dirty.Min.X - bounds.Min.X) * 4
			row := dst[start : start+run.dirty.Dx()*4]
			for i := 0; i < len(row); i += 4 {
				row[i], row[i+1], row[i+2], row[i+3] = r, g, b, 255
			}
		}
	}
	run.r, run.g, run.b = ColourToRGBA(t.ink, depth, pal)
	if t.single {
		if g := cache.Get(t.id, t.data[0]); g != nil {
			run.blit(g)
		}
	} else {
		run.walk(t.data)
	}
	return run.dirty
}

// walk reads glyph runs separated by ADD and USE fragment commands.
// A stored fragment contains only glyph indices and their advances.
func (r *glyphRun) walk(data []byte) {
	for i := 0; i >= 0 && i < len(data); {
		switch data[i] {
		case 0xff:
			i = r.addFragment(data, i)
		case 0xfe:
			if len(data)-i < 2 {
				return
			}
			fragment := r.cache.GetFragment(data[i+1])
			i = r.position(data, i+2)
			if i < 0 || r.indices(fragment, 0) != len(fragment) {
				return
			}
		default:
			i = r.indices(data, i)
		}
	}
}

// addFragment stores the byte count preceding the ADD marker. The
// three command bytes are excluded from the count.
func (r *glyphRun) addFragment(data []byte, i int) int {
	if len(data)-i < 3 {
		return -1
	}
	size := int(data[i+2])
	if size == 0 || size > i {
		return -1
	}
	r.cache.SetFragment(data[i+1], data[i-size:i])
	return i + 3
}

// indices stops at the next fragment command or a short advance.
// It never interprets a cached fragment as another replay command.
func (r *glyphRun) indices(data []byte, i int) int {
	for i < len(data) && data[i] < 0xfe {
		index := data[i]
		i = r.position(data, i+1)
		if i < 0 {
			return -1
		}
		r.glyph(index)
	}
	return i
}

// position consumes an explicit advance before a variable-pitch glyph
// or fragment. Only 0x80 introduces an unsigned little-endian word.
func (r *glyphRun) position(data []byte, i int) int {
	if r.step != 0 || r.flags&0x20 != 0 {
		return i
	}
	if i >= len(data) || data[i] > 0x80 {
		return -1
	}
	advance := int(data[i])
	i++
	if advance == 0x80 {
		if len(data)-i < 2 {
			return -1
		}
		advance = int(binary.LittleEndian.Uint16(data[i:]))
		i += 2
	}
	r.advance(advance)
	return i
}

// advance follows the direction in the text acceleration flags.
func (r *glyphRun) advance(distance int) {
	if r.flags&8 != 0 {
		distance = -distance
	}
	if r.flags&4 != 0 {
		r.pos.Y += distance
	} else {
		r.pos.X += distance
	}
}

// glyph preserves fixed spacing even when a cache entry is missing.
func (r *glyphRun) glyph(index byte) {
	distance := int(r.step)
	if g := r.cache.Get(r.id, index); g != nil {
		r.blit(g)
		if r.flags&0x20 != 0 {
			distance = int(g.CX)
		}
	}
	r.advance(distance)
}

// blit clips once, then expands only visible MSB-first glyph bits.
// The source starts at its top row and the destination at its bottom.
func (r *glyphRun) blit(g *CachedGlyph) {
	origin := r.pos.Add(image.Pt(int(g.X), int(g.Y)))
	size := image.Pt(int(g.CX), int(g.CY))
	stride := (size.X + 7) / 8
	clip := image.Rectangle{Min: origin, Max: origin.Add(size)}.Intersect(r.bounds)
	if clip.Empty() || len(g.Data) < stride*size.Y {
		return
	}
	r.dirty = r.dirty.Union(clip)
	for y := clip.Min.Y; y < clip.Max.Y; y++ {
		src := (y - origin.Y) * stride
		row := g.Data[src : src+stride]
		dst := ((r.bounds.Max.Y-1-y)*r.bounds.Dx() + clip.Min.X - r.bounds.Min.X) * 4
		pixels := r.pixels[dst : dst+clip.Dx()*4]
		for x := range clip.Dx() {
			bit := x + clip.Min.X - origin.X
			if row[bit/8]&(0x80>>(bit&7)) != 0 {
				i := x * 4
				pixels[i], pixels[i+1], pixels[i+2], pixels[i+3] = r.r, r.g, r.b, 255
			}
		}
	}
}
