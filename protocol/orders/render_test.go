package orders

import (
	"bytes"
	"slices"
	"testing"
)

// TestRenderFastGlyphInline follows a complete order through decoding,
// inline cache replacement and both rendering paths.
func TestRenderFastGlyphInline(t *testing.T) {
	packet := []byte{
		9, 24, 0xff, 0x7f, 2, 0, 1, 1, 2, 3, 9, 8, 7,
		0, 0, 0, 0, 3, 0, 2, 0,
		0, 0, 15, 0, 0, 0, 0, 0x80, // opaque area equals the text box
		1, 0, 2, 0,
		11, 42, 0x41, 0x42, 3, 2, 0xa0, 0x40, 0xaa, 0xbb, 0x41, 0,
	}
	state := InitialState()
	seen := decodeBatch(t, &state, packet, 1)
	if len(seen) != 1 || seen[0].Type != 24 {
		t.Fatalf("FastGlyph order = %v", seen)
	}
	ink, paper := []byte{1, 2, 3, 255}, []byte{9, 8, 7, 255}
	want := slices.Concat(paper, ink, paper, ink, paper, ink)
	var cache GlyphCache
	s := &state.FastGlyph
	pixels, x, y, w, h, _ := RenderFastGlyph(nil, s, &cache, 24, nil)
	if x != 0 || y != 0 || w != 3 || h != 2 || !bytes.Equal(pixels, want) {
		t.Fatalf("inline tile = %d,%d %dx%d %x", x, y, w, h, pixels)
	}
	fb := make([]byte, len(want))
	var direct GlyphCache
	x, y, w, h = RenderFastGlyphFB(fb, 3, 2, s, &direct, 24, nil)
	if x != 0 || y != 0 || w != 3 || h != 2 || !bytes.Equal(fb, want) {
		t.Fatalf("direct inline glyph = %d,%d %dx%d %x", x, y, w, h, fb)
	}
	clear(s.VarBytes[1:])
	s.VarLen = 1
	g := cache.Get(2, 42)
	if g == nil || g.X != -1 || g.Y != -2 || g.CX != 3 || g.CY != 2 || !bytes.Equal(g.Data, []byte{0xa0, 0x40}) {
		t.Fatalf("cached glyph = %+v", g)
	}
	pixels, _, _, _, _, _ = RenderFastGlyph(nil, s, &cache, 24, nil)
	if !bytes.Equal(pixels, want) {
		t.Fatalf("replayed glyph = %x", pixels)
	}
}

// TestInlineGlyphLengths checks extended geometry and a two-byte
// Unicode trailer. A short replacement cannot redraw the old bitmap.
func TestInlineGlyphLengths(t *testing.T) {
	body := slices.Concat([]byte{0xc1, 1, 0x81, 0x2c, 0x80, 0x80, 1}, bytes.Repeat([]byte{0xaa}, 16), []byte{0x42, 0})
	g, ok := inlineGlyph(body)
	if !ok || g.X != -257 || g.Y != 300 || g.CX != 128 || g.CY != 1 || len(g.Data) != 16 {
		t.Fatalf("extended geometry = %+v", g)
	}
	var cache GlyphCache
	cache.Set(0, 7, &CachedGlyph{CX: 1, CY: 1, Data: []byte{0x80}})
	s := FastIndexState{BkRight: 1, BkBottom: 1, BackColor: 255}
	s.VarBytes[0] = 7
	copy(s.VarBytes[1:], body)
	// With only the index this is a valid cache reference.
	for n := 1; n < len(body); n++ {
		s.VarLen = byte(1 + n)
		pixels, _, _, _, _, _ := RenderFastGlyph(nil, &s, &cache, 24, nil)
		if pixels != nil || !bytes.Equal(cache.Get(0, 7).Data, []byte{0x80}) {
			t.Fatalf("accepted partial inline glyph with %d bytes", n)
		}
	}
}

// TestGlyphFragments checks fixed spacing after a miss, ADD byte counts,
// replay at a new position, and unpainted background pixels.
func TestGlyphFragments(t *testing.T) {
	var cache GlyphCache
	cache.Set(0, 7, &CachedGlyph{CX: 1, CY: 1, Data: []byte{0x80}})
	s := GlyphIndexState{UlCharInc: 2, BackColor: 0x030201, ForeColor: 9, FOpRedundant: 1,
		BkLeft: 3, BkTop: 1, BkRight: 10, BkBottom: 2, X: 3, Y: 1,
		VarLen: 7, VarBytes: [256]byte{6, 7, 0xff, 23, 2, 0xfe, 23}}
	pixels, x, y, w, h, _ := RenderGlyphIndex(bytes.Repeat([]byte{0x55}, 28), &s, &cache, 24, nil)
	if x != 3 || y != 1 || w != 7 || h != 1 || !bytes.Equal(cache.GetFragment(23), []byte{6, 7}) {
		t.Fatalf("fragment %x at %d,%d %dx%d", cache.GetFragment(23), x, y, w, h)
	}
	want := make([]byte, 28)
	copy(want[8:], []byte{1, 2, 3, 255})
	copy(want[24:], []byte{1, 2, 3, 255})
	if !bytes.Equal(pixels, want) {
		t.Fatalf("repeated fragment = %x, want %x", pixels, want)
	}
	fb := make([]byte, 10*2*4)
	x, y, w, h = RenderGlyphIndexFB(fb, 10, 2, &s, &cache, 24, nil)
	if x != 5 || y != 1 || w != 5 || h != 1 || !bytes.Equal(fb[12:40], want) {
		t.Fatalf("fragment damage = %d,%d %dx%d %x", x, y, w, h, fb)
	}
}

// TestGlyphAdvances checks unsigned distances, fragment placement and
// incomplete variable-pitch glyphs at a previously valid position.
func TestGlyphAdvances(t *testing.T) {
	var cache GlyphCache
	cache.Set(0, 7, &CachedGlyph{CX: 1, CY: 1, Data: []byte{0x80}})
	cache.SetFragment(3, []byte{7, 0})
	s := GlyphIndexState{BkRight: 5, BkBottom: 1, X: -32767, BackColor: 0x55, VarLen: 7,
		VarBytes: [256]byte{7, 0x80, 0, 0x80, 0xfe, 3, 2}}
	pixels, _, _, _, _, _ := RenderGlyphIndex(nil, &s, &cache, 24, nil)
	want := []byte{0, 0, 0, 0, 0x55, 0, 0, 255, 0, 0, 0, 0, 0x55, 0, 0, 255, 0, 0, 0, 0}
	if !bytes.Equal(pixels, want) {
		t.Fatalf("variable spacing = %x, want %x", pixels, want)
	}
	s.X = 0
	for _, short := range [][]byte{{7}, {7, 0x80}, {7, 0x80, 1}, {7, 0x81, 0, 0}, {0xfe, 3}, {0xfe, 3, 0x80, 1}} {
		s.VarLen = byte(copy(s.VarBytes[:], short))
		fb := bytes.Clone(want)
		_, _, w, h := RenderGlyphIndexFB(fb, 5, 1, &s, &cache, 24, nil)
		if w != 0 || h != 0 || !bytes.Equal(fb, want) {
			t.Fatalf("partial advance %x painted pixels", short)
		}
	}
}

// TestFastIndexPlacement exercises both origin sentinels, a partially
// omitted opaque rectangle and a clipped glyph at a nonzero tile origin.
func TestFastIndexPlacement(t *testing.T) {
	var cache GlyphCache
	cache.Set(1, 7, &CachedGlyph{X: -1, CX: 3, CY: 1, Data: []byte{0x60}})
	s := FastIndexState{CacheID: 1, FDrawing: 0x0102, BkLeft: 1, BkTop: 1, BkRight: 5, BkBottom: 2,
		X: -32768, Y: -32768, OpTop: 13, OpRight: 4, OpBottom: -32768, ForeColor: 9, BackColor: 5,
		VarLen: 2, VarBytes: [256]byte{7, 7}}
	before := s
	pixels, x, y, w, h, _ := RenderFastIndex(nil, &s, &cache, 24, nil)
	want := bytes.Repeat([]byte{5, 0, 0, 255}, 4)
	if x != 1 || y != 1 || w != 4 || h != 1 || !bytes.Equal(pixels, want) {
		t.Fatalf("fast tile = %d,%d %dx%d %x", x, y, w, h, pixels)
	}
	s.VarLen = 1
	fb := make([]byte, 5*2*4)
	x, y, w, h = RenderFastIndexFB(fb, 5, 2, &s, &cache, 24, nil)
	want = []byte{0, 0, 0, 0, 5, 0, 0, 255, 5, 0, 0, 255, 9, 0, 0, 255, 0, 0, 0, 0}
	if x != 0 || y != 1 || w != 4 || h != 1 || !bytes.Equal(fb[:20], want) {
		t.Fatalf("fast framebuffer = %d,%d %dx%d %x", x, y, w, h, fb)
	}
	s.VarLen = 2
	if s != before {
		t.Fatal("rendering changed saved wire coordinates")
	}
}

// TestGlyphDirections checks implicit widths and vertical reverse text.
func TestGlyphDirections(t *testing.T) {
	var cache GlyphCache
	cache.Set(0, 1, &CachedGlyph{CX: 2, CY: 1, Data: []byte{0x80}})
	s := GlyphIndexState{FlAccel: 0x23, BkRight: 4, BkBottom: 1, BackColor: 1, VarLen: 2, VarBytes: [256]byte{1, 1}}
	pixels, _, _, _, _, _ := RenderGlyphIndex(nil, &s, &cache, 24, nil)
	if !bytes.Equal(pixels, []byte{1, 0, 0, 255, 0, 0, 0, 0, 1, 0, 0, 255, 0, 0, 0, 0}) {
		t.Fatalf("implicit width = %x", pixels)
	}
	s.FlAccel, s.UlCharInc, s.Y, s.BkRight, s.BkBottom = 0x0d, 2, 2, 1, 3
	pixels, _, _, _, _, _ = RenderGlyphIndex(nil, &s, &cache, 24, nil)
	if !bytes.Equal(pixels, []byte{1, 0, 0, 255, 0, 0, 0, 0, 1, 0, 0, 255}) {
		t.Fatalf("vertical text = %x", pixels)
	}
}

// TestOrderSurfaces checks the common allocation limit, intersection
// of the dirty area with the screen, and a short destination.
func TestOrderSurfaces(t *testing.T) {
	buf := []byte{9, 8, 7, 6}
	rect := OpaqueRectState{Width: 1, Height: 1, ColorR: 1, ColorG: 2, ColorB: 3}
	pixels, _, _, _, _, _ := RenderOpaqueRect(buf, &rect, 24, nil)
	if !bytes.Equal(pixels, []byte{1, 2, 3, 255}) {
		t.Fatalf("opaque pixel = %x", pixels)
	}
	rect.Width, rect.Height = 8193, 8192
	pixels, _, _, _, _, out := RenderOpaqueRect(buf, &rect, 24, nil)
	if pixels != nil || !bytes.Equal(out, buf) {
		t.Fatal("oversized opaque rectangle returned a tile")
	}
	var cache GlyphCache
	s := GlyphIndexState{BkRight: 8193, BkBottom: 8192, OpLeft: -1, OpTop: -1, OpRight: 1, OpBottom: 1, ForeColor: 5}
	pixels, _, _, _, _, out = RenderGlyphIndex(buf, &s, &cache, 24, nil)
	if pixels != nil || !bytes.Equal(out, buf) {
		t.Fatal("oversized glyph rectangle returned a tile")
	}
	x, y, w, h := RenderGlyphIndexFB(buf, 1, 1, &s, &cache, 24, nil)
	if x != 0 || y != 0 || w != 1 || h != 1 || !bytes.Equal(buf, []byte{5, 0, 0, 255}) {
		t.Fatalf("clipped fill = %d,%d %dx%d %x", x, y, w, h, buf)
	}
	s.ForeColor = 7
	_, _, w, h = RenderGlyphIndexFB(buf, 2, 1, &s, &cache, 24, nil)
	if w != 0 || h != 0 || buf[0] != 5 {
		t.Fatal("short framebuffer was modified")
	}
}
